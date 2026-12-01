/*
 * Package: server
 * File: handlers_shazam.go
 * Purpose: Audio DSP acoustic fingerprinting and Shazam song recognition HTTP handlers.
 * Subsystem: Shazam & Audio Fingerprinting
 */

package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/cubicreates/unbound-engine/pkg/ai"
	"github.com/cubicreates/unbound-engine/pkg/shazam"
	"github.com/cubicreates/unbound-engine/pkg/ytmusic"
)

// handleLyricsRecognize handles multi-candidate song recognition from typed or sung lyrics.
// Route: POST /api/v1/recognize/lyrics or GET /api/v1/recognize/lyrics?q=...
func (s *Server) handleLyricsRecognize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var query, mode string
	limit := 8

	if r.Method == http.MethodGet {
		query = strings.TrimSpace(r.URL.Query().Get("q"))
		if query == "" {
			query = strings.TrimSpace(r.URL.Query().Get("query"))
		}
		mode = strings.TrimSpace(r.URL.Query().Get("mode"))
		if lStr := r.URL.Query().Get("limit"); lStr != "" {
			if l, err := strconv.Atoi(lStr); err == nil && l > 0 {
				limit = l
			}
		}
	} else {
		type LyricsRecReq struct {
			Query string `json:"query"`
			Mode  string `json:"mode"`
			Limit int    `json:"limit"`
		}
		var req LyricsRecReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request payload: "+err.Error())
			return
		}
		query = strings.TrimSpace(req.Query)
		mode = strings.TrimSpace(req.Mode)
		if req.Limit > 0 {
			limit = req.Limit
		}
	}

	if query == "" {
		writeError(w, http.StatusBadRequest, "query parameter is required")
		return
	}

	if s.lyricsRec == nil {
		writeError(w, http.StatusServiceUnavailable, "lyrics recognizer not initialized")
		return
	}

	resp, err := s.lyricsRec.Recognize(r.Context(), query, mode, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleShazamDSP computes 16kHz audio DSP FFT, extracts peak constellation map, and encodes into binary signature.
func (s *Server) handleShazamDSP(w http.ResponseWriter, r *http.Request) {
	sampleRate := 16000
	durationSec := 4
	numSamples := sampleRate * durationSec
	samples := make([]float32, numSamples)

	// Synthesize multi-frequency harmonic acoustic chord (A4 440Hz, E5 660Hz, C#6 1108Hz, D7 2349Hz)
	for i := 0; i < numSamples; i++ {
		tSec := float64(i) / float64(sampleRate)
		samples[i] = float32(
			(0.4*math.Sin(2*math.Pi*440*tSec) +
				0.3*math.Sin(2*math.Pi*660*tSec) +
				0.2*math.Sin(2*math.Pi*1108*tSec) +
				0.1*math.Sin(2*math.Pi*2349*tSec)) * 20000.0,
		)
	}

	cmap, err := shazam.ExtractConstellationMap(samples, sampleRate)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	sig, err := shazam.EncodeConstellationToSignature(cmap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	samplePeaks := cmap.Peaks
	if len(samplePeaks) > 8 {
		samplePeaks = samplePeaks[:8]
	}

	resp := map[string]any{
		"sample_rate":       sampleRate,
		"duration_ms":       cmap.DurationMs,
		"peak_count":        len(cmap.Peaks),
		"landmark_count":    sig.LandmarkCount,
		"binary_size_bytes": len(sig.BinaryData),
		"signature_uri":     sig.Base64URI,
		"bands":             shazam.FrequencyBands,
		"sample_peaks":      samplePeaks,
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleShazamRecognize handles audio recognition from raw signature payload or base64 PCM.
func (s *Server) handleShazamRecognize(w http.ResponseWriter, r *http.Request) {
	type ShazamReq struct {
		SignatureURI string `json:"signature_uri"`
		DurationMs   int64  `json:"duration_ms"`
		PCMData      string `json:"pcm_data"`
		PCMBase64    string `json:"pcm_base64"`
		SampleRate   int    `json:"sample_rate"`
	}

	var req ShazamReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}

	b64PCM := req.PCMData
	if b64PCM == "" {
		b64PCM = req.PCMBase64
	}
	if b64PCM != "" {
		rawBytes, err := base64.StdEncoding.DecodeString(b64PCM)
		if err != nil || len(rawBytes) < 1024 {
			writeError(w, http.StatusBadRequest, "valid base64 PCM audio is required")
			return
		}
		sr := req.SampleRate
		if sr <= 0 {
			sr = 16000
		}
		samples, isSilent, stats, err := shazam.DecodeAudioBytesTo16kMono(rawBytes, sr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed decoding PCM audio: "+err.Error())
			return
		}
		if isSilent {
			writeJSON(w, http.StatusOK, map[string]any{
				"matched": false,
				"reason":  "mic_muted",
				"message": "Microphone returned silent audio (0 signal). Please check microphone permission or move closer.",
				"rms":     stats.ACRMS,
			})
			return
		}
		res, cmap, _, err := s.shazamClient.RecognizePCM(r.Context(), samples, 16000)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"matched": false,
				"reason":  "upstream_error",
				"error":   err.Error(),
			})
			return
		}
		s.writeShazamMatchResponse(w, res, cmap, stats)
		return
	}

	if req.SignatureURI == "" {
		writeError(w, http.StatusBadRequest, "valid 'signature_uri' or 'pcm_data' is required")
		return
	}

	if req.DurationMs <= 0 {
		req.DurationMs = 4000
	}

	sig := &shazam.SignaturePayload{
		DurationMs: req.DurationMs,
		Base64URI:  req.SignatureURI,
	}

	res, err := s.shazamClient.RecognizeSignature(r.Context(), sig)
	if err != nil {
		offlineRes, offErr := shazam.MatchOffline(r.Context(), s.repo, "")
		if offErr == nil && offlineRes != nil && offlineRes.Matched {
			writeJSON(w, http.StatusOK, offlineRes)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"matched": false,
			"error":   err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, res)
}

// handleShazamFile handles audio recognition from a local audio file path with offline database fallback.
func (s *Server) handleShazamFile(w http.ResponseWriter, r *http.Request) {
	type FileReq struct {
		FilePath string `json:"file_path"`
	}

	var req FileReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.FilePath == "" {
		writeError(w, http.StatusBadRequest, "valid 'file_path' is required")
		return
	}

	// 1. Check local SQLite offline vault for matching fingerprint (< 2ms)
	offlineRes, _ := shazam.MatchOffline(r.Context(), s.repo, req.FilePath)
	if offlineRes != nil && offlineRes.Matched {
		writeJSON(w, http.StatusOK, offlineRes)
		return
	}

	// 2. Read real PCM/WAV audio samples from file (supports any WAV sample rate & channel count)
	rawBytes, readErr := os.ReadFile(req.FilePath)
	if readErr != nil || len(rawBytes) < 3200 {
		writeJSON(w, http.StatusOK, offlineRes)
		return
	}

	samples, isSilent, _, err := shazam.DecodeAudioBytesTo16kMono(rawBytes, 16000)
	if err != nil || isSilent {
		writeJSON(w, http.StatusOK, offlineRes)
		return
	}

	res, _, _, err := s.shazamClient.RecognizePCM(r.Context(), samples, 16000)
	if err != nil || res == nil {
		writeJSON(w, http.StatusOK, offlineRes)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

// handleShazamIdentify handles end-to-end acoustic song recognition from raw 16kHz 16-bit mono PCM bytes
// or JSON payload, extracts spectral constellation landmarks, generates SigX binary signatures, and queries Shazam.
func (s *Server) handleShazamIdentify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST method required")
		return
	}

	contentType := r.Header.Get("Content-Type")
	var samples []float32
	var stats shazam.AudioStats
	sampleRate := 16000

	if strings.Contains(contentType, "application/octet-stream") || strings.Contains(contentType, "audio/") || strings.Contains(contentType, "raw") {
		// Read raw 16-bit little-endian PCM or WAV bytes from request body
		rawBytes, err := io.ReadAll(r.Body)
		if err != nil || len(rawBytes) < 3200 { // at least 100ms
			writeError(w, http.StatusBadRequest, "valid PCM audio stream required (minimum 100ms)")
			return
		}

		decoded, isSilent, decStats, err := shazam.DecodeAudioBytesTo16kMono(rawBytes, 16000)
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed decoding audio stream: "+err.Error())
			return
		}
		if isSilent {
			log.Printf("[SHAZAM] Digital silence received (%d bytes, dcMean=%.2f, acPeak=%.2f)", len(rawBytes), decStats.DCMean, decStats.ACPeak)
			writeJSON(w, http.StatusOK, map[string]any{
				"matched": false,
				"reason":  "mic_muted",
				"message": "Microphone returned silent audio (0 signal). Please check microphone permission or move closer.",
				"rms":     decStats.ACRMS,
			})
			return
		}
		samples = decoded
		stats = decStats
		sampleRate = 16000
	} else {
		// Try JSON decode (supports samples array, pcm_base64, pcm_data, or signature_uri)
		type IdentifyReq struct {
			PCMBase64    string    `json:"pcm_base64"`
			PCMData      string    `json:"pcm_data"`
			Samples      []float32 `json:"samples"`
			SampleRate   int       `json:"sample_rate"`
			SignatureURI string    `json:"signature_uri"`
			DurationMs   int64     `json:"duration_ms"`
		}
		var req IdentifyReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "failed decoding request payload: "+err.Error())
			return
		}

		if req.SampleRate > 0 {
			sampleRate = req.SampleRate
		}

		if req.SignatureURI != "" {
			dur := req.DurationMs
			if dur <= 0 {
				dur = 4000
			}
			sig := &shazam.SignaturePayload{
				DurationMs: dur,
				Base64URI:  req.SignatureURI,
			}
			res, err := s.shazamClient.RecognizeSignature(r.Context(), sig)
			if err != nil {
				offlineRes, offErr := shazam.MatchOffline(r.Context(), s.repo, "")
				if offErr == nil && offlineRes != nil && offlineRes.Matched {
					writeJSON(w, http.StatusOK, offlineRes)
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"matched": false,
					"reason":  "upstream_error",
					"error":   err.Error(),
				})
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}

		b64PCM := req.PCMBase64
		if b64PCM == "" {
			b64PCM = req.PCMData
		}

		if len(req.Samples) > 0 {
			if sampleRate != 16000 {
				req.Samples = shazam.ResampleTo16kHz(req.Samples, sampleRate)
				sampleRate = 16000
			}
			conditioned, decStats := shazam.ConditionSamplesS16LE(req.Samples)
			if decStats.IsDigitalSilence {
				writeJSON(w, http.StatusOK, map[string]any{
					"matched": false,
					"reason":  "mic_muted",
					"message": "Microphone returned silent audio (0 signal). Please check microphone permission or move closer.",
					"rms":     decStats.ACRMS,
				})
				return
			}
			samples = conditioned
			stats = decStats
		} else if b64PCM != "" {
			rawBytes, err := base64.StdEncoding.DecodeString(b64PCM)
			if err != nil || len(rawBytes) < 3200 {
				writeError(w, http.StatusBadRequest, "invalid pcm_base64 payload")
				return
			}
			decoded, isSilent, decStats, err := shazam.DecodeAudioBytesTo16kMono(rawBytes, sampleRate)
			if err != nil {
				writeError(w, http.StatusBadRequest, "failed decoding pcm_base64 payload: "+err.Error())
				return
			}
			if isSilent {
				writeJSON(w, http.StatusOK, map[string]any{
					"matched": false,
					"reason":  "mic_muted",
					"message": "Microphone returned silent audio (0 signal). Please check microphone permission or move closer.",
					"rms":     decStats.ACRMS,
				})
				return
			}
			samples = decoded
			stats = decStats
			sampleRate = 16000
		}
	}

	if len(samples) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"matched": false,
			"reason":  "no_samples",
			"message": "No valid audio samples extracted.",
		})
		return
	}

	// 1. Generate ShazamIO SigX signatures and query Shazam discovery
	res, cmap, recStats, err := s.shazamClient.RecognizePCM(r.Context(), samples, sampleRate)
	if recStats.SampleCount > 0 {
		stats = recStats
	}
	peakCount := 0
	if cmap != nil {
		peakCount = len(cmap.Peaks)
	}
	log.Printf("[SHAZAM] Processed %d samples (acRMS=%.1f, gain=%.1fx, peaks=%d, duration=%dms)", len(samples), stats.ACRMS, stats.AppliedGain, peakCount, stats.DurationMs)

	if err != nil {
		log.Printf("[SHAZAM] Cloud discovery failed: %v, checking offline vault", err)
		offlineRes, offErr := shazam.MatchOffline(r.Context(), s.repo, "")
		if offErr == nil && offlineRes != nil && offlineRes.Matched {
			writeJSON(w, http.StatusOK, offlineRes)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"matched":    false,
			"reason":     "upstream_error",
			"peak_count": peakCount,
			"rms":        stats.ACRMS,
			"message":    "Could not reach Shazam recognition service. Check your internet connection.",
			"error":      err.Error(),
		})
		return
	}

	s.writeShazamMatchResponse(w, res, cmap, stats)
}

func (s *Server) writeShazamMatchResponse(w http.ResponseWriter, res *shazam.MatchResult, cmap *shazam.ConstellationMap, stats shazam.AudioStats) {
	if res == nil || !res.Matched {
		peakCount := 0
		if cmap != nil {
			peakCount = len(cmap.Peaks)
		}
		retryMs := int64(0)
		latencyMs := int64(0)
		source := "SHAZAM_CLOUD"
		if res != nil {
			retryMs = res.RetryMs
			latencyMs = res.LatencyMs
			if res.Source != "" {
				source = res.Source
			}
		}
		log.Printf("[SHAZAM] No match found on Shazam discovery gateway (peaks=%d, acRMS=%.1f)", peakCount, stats.ACRMS)
		writeJSON(w, http.StatusOK, map[string]any{
			"matched":     false,
			"reason":      "no_match",
			"retry_ms":    retryMs,
			"peak_count":  peakCount,
			"rms":         stats.ACRMS,
			"duration_ms": stats.DurationMs,
			"latency_ms":  latencyMs,
			"source":      source,
			"message":     "Audio captured clearly, no Shazam song match yet. Keep holding near the music, or tap the Mic icon to search spoken/sung lyrics.",
		})
		return
	}

	variants := s.resolveAcousticVariants(context.Background(), res.Title, res.Artist, res.Album, res.CoverArtURL, res.TrackID)
	resolvedID := res.TrackID
	if len(variants) > 0 {
		if topID, ok := variants[0]["id"].(string); ok && ytmusic.IsValidYouTubeVideoID(topID) {
			resolvedID = topID
		}
	}
	durationMs := stats.DurationMs
	if cmap != nil && cmap.DurationMs > 0 {
		durationMs = cmap.DurationMs
	}
	log.Printf("[SHAZAM] Recognition success: matched=true, title=%s, artist=%s, resolvedID=%s", res.Title, res.Artist, resolvedID)

	resp := map[string]any{
		"matched":         true,
		"early_exit":      durationMs < 6000,
		"duration_ms":     durationMs,
		"confidence":      0.96,
		"track_id":        resolvedID,
		"id":              resolvedID,
		"shazam_key":      res.TrackID,
		"title":           res.Title,
		"artist":          res.Artist,
		"album":           res.Album,
		"genre":           res.Genre,
		"release_year":    res.ReleaseYear,
		"cover_art_url":   res.CoverArtURL,
		"cover_url":       res.CoverArtURL,
		"thumbnail":       res.CoverArtURL,
		"isrc":            res.ISRC,
		"shazam_url":      res.ShazamURL,
		"apple_music_url": res.AppleMusicURL,
		"spotify_url":     res.SpotifyURL,
		"youtube_url":     res.YouTubeURL,
		"latency_ms":      res.LatencyMs,
		"source":          res.Source,
		"variants":        variants,
		"candidates":      variants,
	}
	writeJSON(w, http.StatusOK, resp)
}

var (
	remixKeywordRegex = regexp.MustCompile(`(?i)\b(remix|mix|club mix|radio edit|acoustic|cover|slowed|reverb|sped up|speed up|bootleg|flip|vip|mashup|live|tribute|orchestral|version|instrumental)\b`)
	parenRemixRegex   = regexp.MustCompile(`(?i)\s*[\(\[\{][^\)\]\}]*(?:remix|mix|edit|acoustic|cover|slowed|reverb|sped up|speed up|bootleg|flip|vip|mashup|live|tribute|orchestral|version|feat\.?|ft\.?|featuring)[^\)\]\}]*[\)\]\}]`)
	dashRemixRegex    = regexp.MustCompile(`(?i)\s*-\s*.*(?:remix|mix|edit|acoustic|cover|slowed|reverb|sped up|speed up|bootleg|flip|vip|mashup|live|tribute|version).*`)
	featArtistRegex   = regexp.MustCompile(`(?i)\s+(?:feat\.?|ft\.?|featuring|vs\.?|x|&)\s+`)
)

func cleanRemixTitle(title string) string {
	res := parenRemixRegex.ReplaceAllString(title, "")
	res = dashRemixRegex.ReplaceAllString(res, "")
	return strings.TrimSpace(res)
}

func cleanRemixArtist(artist string) string {
	parts := featArtistRegex.Split(artist, 2)
	if len(parts) > 0 {
		return strings.TrimSpace(parts[0])
	}
	return strings.TrimSpace(artist)
}

func isRemixIndicator(s string) bool {
	return remixKeywordRegex.MatchString(s)
}

// resolveAcousticVariants generates disambiguated version choices using Edge AI:
// 1. If detected track is the original, badges it as Original and avoids recommending remixes as original.
// 2. If detected track is a remix/variant, finds and features the Canonical Original Version.
// 3. Provides clean streaming alternatives without false remix labels.
func (s *Server) resolveAcousticVariants(ctx context.Context, title, artist, album, coverURL, trackID string) []map[string]any {
	var variants []map[string]any

	// 1. Analyze detected track using Edge AI to deduce if it is a remix/variant or original
	resolution := ai.DeduceCanonicalOriginal(title, artist)
	isDetectedRemix := resolution.IsRemixOrCover

	// Radar match variant
	radarBadge := "Acoustic Radar Match"
	radarExpl := "Identified via Shazam Acoustic Radar"
	if !isDetectedRemix {
		radarExpl = "Identified authentic original song from audio stream"
	} else if resolution.RemixDetail != "" {
		radarExpl = fmt.Sprintf("Identified %s from audio stream", resolution.RemixDetail)
	}

	radarVariant := map[string]any{
		"id":              trackID,
		"title":           title,
		"artist":          artist,
		"album":           album,
		"cover_url":       coverURL,
		"thumbnail_url":   coverURL,
		"badge":           radarBadge,
		"relevance_label": radarBadge,
		"confidence":      0.96,
		"match_source":    "shazam",
		"is_original":     !isDetectedRemix,
		"is_radar_match":  true,
		"explanation":     radarExpl,
		"source":          "shazam",
	}
	variants = append(variants, radarVariant)

	// 2. Always resolve a playable 11-char YouTube Music videoId (for both original songs and remixes)
	// so instant playback works on both Home and Search without stream-resolution retries.
	if s.ytClient != nil && (resolution.CanonicalTitle != "" || title != "") {
		searchQuery := strings.TrimSpace(fmt.Sprintf("%s %s", resolution.CanonicalTitle, resolution.CanonicalArtist))
		if searchQuery == "" {
			searchQuery = strings.TrimSpace(fmt.Sprintf("%s %s", title, artist))
		}
		tracks, err := s.ytClient.SearchMusic(ctx, searchQuery, "songs")
		if err != nil || len(tracks) == 0 {
			tracks, err = s.ytClient.SearchWithCategory(ctx, searchQuery, "music")
		}
		if err == nil && len(tracks) > 0 {
			var origFound bool
			var radarIDAssigned bool
			seenIDs := map[string]bool{trackID: true}
			for _, t := range tracks {
				if t.ItemType == "album" || t.ItemType == "artist" || t.ItemType == "playlist" ||
					strings.HasPrefix(t.ID, "UC") || strings.HasPrefix(t.ID, "MPREb_") ||
					!ytmusic.IsValidYouTubeVideoID(t.ID) {
					continue
				}
				if seenIDs[t.ID] {
					continue
				}
				seenIDs[t.ID] = true

				candidateIsRemix := ai.IsCandidateRemixOrVariant(t.Title)

				// Assign playable YouTube ID to the primary Radar Match when it matches the detected song
				if !radarIDAssigned && (!isDetectedRemix || candidateIsRemix) {
					variants[len(variants)-1]["id"] = t.ID
					if t.DurationMs > 0 {
						variants[len(variants)-1]["duration_ms"] = t.DurationMs
					}
					if coverURL == "" && t.ThumbnailURL != "" {
						variants[len(variants)-1]["cover_url"] = t.ThumbnailURL
						variants[len(variants)-1]["thumbnail_url"] = t.ThumbnailURL
					}
					radarIDAssigned = true
				}

				// If detected track was a remix, also attach the CANONICAL ORIGINAL at the top!
				if isDetectedRemix && !origFound && !candidateIsRemix {
					origVariant := map[string]any{
						"id":              t.ID,
						"title":           t.Title,
						"artist":          t.Artist,
						"album":           t.Album,
						"cover_url":       t.ThumbnailURL,
						"thumbnail_url":   t.ThumbnailURL,
						"duration_ms":     t.DurationMs,
						"badge":           "Canonical Original Version",
						"relevance_label": "Canonical Original Version",
						"confidence":      0.94,
						"match_source":    "vibe_ai",
						"is_original":     true,
						"is_radar_match":  false,
						"explanation":     "Edge AI resolved the authentic original recording",
						"source":          "vibe_ai",
					}
					// Place canonical original right at the top
					variants = append([]map[string]any{origVariant}, variants...)
					origFound = true
					continue
				}

				if len(variants) < 6 && !strings.EqualFold(t.ID, trackID) {
					altBadge := "Streaming Alternative"
					if candidateIsRemix {
						altBadge = "Remix Alternative"
					}
					conf := 0.85 - float64(len(variants))*0.04
					if conf < 0.62 {
						conf = 0.62
					}
					altVariant := map[string]any{
						"id":              t.ID,
						"title":           t.Title,
						"artist":          t.Artist,
						"album":           t.Album,
						"cover_url":       t.ThumbnailURL,
						"thumbnail_url":   t.ThumbnailURL,
						"duration_ms":     t.DurationMs,
						"badge":           altBadge,
						"relevance_label": altBadge,
						"confidence":      conf,
						"match_source":    "ytmusic",
						"is_original":     !candidateIsRemix,
						"is_radar_match":  false,
						"explanation":     "Top streaming catalog candidate",
						"source":          "vibe_ai",
					}
					variants = append(variants, altVariant)
				}
			}
		}
	}

	return variants
}
