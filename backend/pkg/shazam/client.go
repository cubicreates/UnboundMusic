/*
 * Package: shazam
 * File: client.go
 * Purpose: Public unauthenticated Shazam discovery client ported from ShazamIO (api.py, misc.py, converter.py, schemas/models.py).
 * Subsystem: Shazam Audio Recognition
 * Concurrency: Thread-safe HTTP client with timeouts and retry handling; safe for concurrent recognition queries.
 */

package shazam

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// MatchResult represents the recognized song metadata from Shazam.
type MatchResult struct {
	Matched       bool   `json:"matched"`
	TrackID       string `json:"track_id"`
	Title         string `json:"title"`
	Artist        string `json:"artist"`
	Album         string `json:"album"`
	Genre         string `json:"genre"`
	ReleaseYear   string `json:"release_year"`
	CoverArtURL   string `json:"cover_art_url"`
	ISRC          string `json:"isrc"`
	ShazamURL     string `json:"shazam_url"`
	AppleMusicURL string `json:"apple_music_url"`
	SpotifyURL    string `json:"spotify_url"`
	YouTubeURL    string `json:"youtube_url,omitempty"`
	RetryMs       int64  `json:"retry_ms,omitempty"`
	LatencyMs     int64  `json:"latency_ms"`
	Source        string `json:"source"` // "SHAZAM_CLOUD" or "LOCAL_OFFLINE_VAULT"
}

// Client coordinates Shazam recognition requests.
type Client struct {
	httpClient      *http.Client
	language        string
	endpointCountry string
}

// NewClient instantiates a new Shazam recognition client aligned with ShazamIO defaults.
func NewClient() *Client {
	return &Client{
		httpClient: &http.Client{
			Timeout: 12 * time.Second,
		},
		language:        "en-US",
		endpointCountry: "US",
	}
}

// RecognizePCM generates ShazamIO SigX signatures from PCM samples (with DC removal, resampling,
// adaptive AGC, and optional trailing high-energy window) and queries Shazam discovery.
func (c *Client) RecognizePCM(ctx context.Context, samples []float32, sampleRate int) (*MatchResult, *ConstellationMap, AudioStats, error) {
	sigs, cmap, stats, err := GenerateSignaturesFromPCM(samples, sampleRate)
	if err != nil {
		return nil, cmap, stats, err
	}
	if stats.IsDigitalSilence || len(sigs) == 0 {
		return &MatchResult{
			Matched: false,
			Source:  "SHAZAM_CLOUD",
		}, cmap, stats, nil
	}

	var lastResult *MatchResult
	var lastErr error
	for _, sig := range sigs {
		res, err := c.RecognizeSignature(ctx, sig)
		if err != nil {
			lastErr = err
			continue
		}
		lastResult = res
		if res != nil && res.Matched {
			return res, cmap, stats, nil
		}
	}

	if lastResult != nil {
		return lastResult, cmap, stats, nil
	}
	if lastErr != nil {
		return nil, cmap, stats, lastErr
	}
	return &MatchResult{Matched: false, Source: "SHAZAM_CLOUD"}, cmap, stats, nil
}

// RecognizeSignature sends a SigX signature payload to Shazam discovery and parses the matched track.
func (c *Client) RecognizeSignature(ctx context.Context, sig *SignaturePayload) (*MatchResult, error) {
	if sig == nil || sig.Base64URI == "" {
		return nil, fmt.Errorf("signature payload cannot be empty")
	}

	start := time.Now()
	nowMs := time.Now().UnixMilli()

	// Exact ShazamIO Converter.data_search payload
	reqBody := map[string]any{
		"timezone": "Europe/Moscow",
		"signature": map[string]any{
			"uri":      sig.Base64URI,
			"samplems": sig.DurationMs,
		},
		"timestamp":   nowMs,
		"context":     map[string]any{},
		"geolocation": map[string]any{},
	}

	jsonBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed encoding recognition request: %w", err)
	}

	countries := []string{c.endpointCountry, "GB", "US"}
	var resp *http.Response
	var lastErr error

	for attempt := 0; attempt < 3; attempt++ {
		country := countries[attempt%len(countries)]
		uuid1 := strings.ToUpper(generateUUID())
		uuid2 := strings.ToUpper(generateUUID())
		endpoint := fmt.Sprintf(
			"https://amp.shazam.com/discovery/v5/%s/%s/iphone/-/tag/%s/%s?sync=true&webv3=true&sampling=true&connected=&shazamapiversion=v3&sharehub=true&hubv5minorversion=v5.1&hidelb=true&video=v3",
			c.language, country, uuid1, uuid2,
		)

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(jsonBytes))
		if reqErr != nil {
			return nil, fmt.Errorf("failed creating HTTP request: %w", reqErr)
		}

		// Match ShazamIO headers; leave Accept-Encoding unset so Go's http.Transport handles gzip transparently.
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Shazam-Platform", "IPHONE")
		req.Header.Set("X-Shazam-AppVersion", "14.1.0")
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Accept-Language", c.language)
		req.Header.Set("User-Agent", RandomUserAgent())

		resp, lastErr = c.httpClient.Do(req)
		if lastErr == nil {
			if resp.StatusCode == http.StatusTooManyRequests ||
				resp.StatusCode == http.StatusInternalServerError ||
				resp.StatusCode == http.StatusBadGateway ||
				resp.StatusCode == http.StatusServiceUnavailable ||
				resp.StatusCode == http.StatusGatewayTimeout {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				lastErr = fmt.Errorf("shazam discovery returned retryable status %d", resp.StatusCode)
				if attempt < 2 && ctx.Err() == nil {
					time.Sleep(time.Duration(250*(attempt+1)) * time.Millisecond)
					continue
				}
				return nil, lastErr
			}
			break
		}
		if attempt < 2 && ctx.Err() == nil {
			time.Sleep(time.Duration(250*(attempt+1)) * time.Millisecond)
			continue
		}
		return nil, fmt.Errorf("shazam discovery request failed: %w", lastErr)
	}
	if resp == nil {
		return nil, fmt.Errorf("shazam discovery request failed: %v", lastErr)
	}
	defer resp.Body.Close()

	elapsed := time.Since(start).Milliseconds()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent {
		return &MatchResult{
			Matched:   false,
			LatencyMs: elapsed,
			Source:    "SHAZAM_CLOUD",
		}, nil
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("shazam discovery returned status %d", resp.StatusCode)
	}

	type ShazamResponse struct {
		RetryMs int64 `json:"retryms"`
		Track   struct {
			Key      json.RawMessage `json:"key"`
			Title    string          `json:"title"`
			Subtitle string          `json:"subtitle"`
			Url      string          `json:"url"`
			ISRC     string          `json:"isrc"`
			Images   struct {
				CoverArt   string `json:"coverart"`
				CoverArtHQ string `json:"coverarthq"`
			} `json:"images"`
			Genres struct {
				Primary string `json:"primary"`
			} `json:"genres"`
			Sections []struct {
				Type       string `json:"type"`
				YouTubeURL string `json:"youtubeurl"`
				Metadata   []struct {
					Title string `json:"title"`
					Text  string `json:"text"`
				} `json:"metadata"`
			} `json:"sections"`
			Hub struct {
				Actions []struct {
					Name string `json:"name"`
					Type string `json:"type"`
					URI  string `json:"uri"`
				} `json:"actions"`
				Options []struct {
					Actions []struct {
						URI string `json:"uri"`
					} `json:"actions"`
				} `json:"options"`
				Providers []struct {
					Type    string `json:"type"`
					Actions []struct {
						URI string `json:"uri"`
					} `json:"actions"`
				} `json:"providers"`
			} `json:"hub"`
		} `json:"track"`
		Matches []struct {
			ID string `json:"id"`
		} `json:"matches"`
	}

	var parsed ShazamResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("failed decoding shazam response JSON: %w", err)
	}

	if parsed.Track.Title == "" && len(parsed.Matches) == 0 {
		return &MatchResult{
			Matched:   false,
			RetryMs:   parsed.RetryMs,
			LatencyMs: elapsed,
			Source:    "SHAZAM_CLOUD",
		}, nil
	}

	trackKey := parseFlexibleID(parsed.Track.Key)

	album := ""
	year := ""
	youtubeURL := ""
	for _, sec := range parsed.Track.Sections {
		if sec.Type == "SONG" {
			for _, meta := range sec.Metadata {
				if meta.Title == "Album" {
					album = meta.Text
				} else if meta.Title == "Released" {
					year = meta.Text
				}
			}
		} else if sec.Type == "VIDEO" && sec.YouTubeURL != "" {
			youtubeURL = sec.YouTubeURL
		}
	}

	coverArt := parsed.Track.Images.CoverArtHQ
	if coverArt == "" {
		coverArt = parsed.Track.Images.CoverArt
	}

	spotifyURL := ""
	for _, prov := range parsed.Track.Hub.Providers {
		if prov.Type == "SPOTIFY" {
			for _, act := range prov.Actions {
				if act.URI != "" {
					spotifyURL = act.URI
					break
				}
			}
		}
	}

	// Match ShazamIO TrackInfo: hub.options[0].actions[0].uri (stripped query), falling back to hub.actions
	appleMusicURL := ""
	if len(parsed.Track.Hub.Options) > 0 && len(parsed.Track.Hub.Options[0].Actions) > 0 {
		rawURI := parsed.Track.Hub.Options[0].Actions[0].URI
		if rawURI != "" {
			if u, uErr := url.Parse(rawURI); uErr == nil {
				u.RawQuery = ""
				appleMusicURL = u.String()
			} else {
				appleMusicURL = rawURI
			}
		}
	}
	if appleMusicURL == "" {
		for _, act := range parsed.Track.Hub.Actions {
			if act.URI != "" {
				appleMusicURL = act.URI
				break
			}
		}
	}

	shazamURL := parsed.Track.Url
	if shazamURL == "" && trackKey != "" {
		shazamURL = fmt.Sprintf("https://www.shazam.com/track/%s", trackKey)
	}

	return &MatchResult{
		Matched:       true,
		TrackID:       trackKey,
		Title:         parsed.Track.Title,
		Artist:        parsed.Track.Subtitle,
		Album:         album,
		Genre:         parsed.Track.Genres.Primary,
		ReleaseYear:   year,
		CoverArtURL:   coverArt,
		ISRC:          parsed.Track.ISRC,
		ShazamURL:     shazamURL,
		SpotifyURL:    spotifyURL,
		AppleMusicURL: appleMusicURL,
		YouTubeURL:    youtubeURL,
		RetryMs:       parsed.RetryMs,
		LatencyMs:     elapsed,
		Source:        "SHAZAM_CLOUD",
	}, nil
}

func parseFlexibleID(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil {
		return asStr
	}
	return strings.Trim(trimmed, `"`)
}

func generateUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
