/*
 * Package: main
 * File: handlers_shazam.go
 * Purpose: Shazam acoustic recognition HTTP handlers for the standalone daemon router.
 * Subsystem: Localhost Daemon API
 * Concurrency: Thread-safe HTTP handlers delegating to pkg/shazam.
 */

package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/cubicreates/unbound-engine/pkg/ai"
	"github.com/cubicreates/unbound-engine/pkg/shazam"
	"github.com/cubicreates/unbound-engine/pkg/ytmusic"
)

// HandleShazamIdentify serves POST /api/v1/shazam/identify and /api/v1/shazam/stream.
func (d *Daemon) HandleShazamIdentify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		d.writeError(w, http.StatusMethodNotAllowed, "POST method required")
		return
	}
	if d.shazamClient == nil {
		d.shazamClient = shazam.NewClient()
	}

	contentType := r.Header.Get("Content-Type")
	var samples []float32
	var stats shazam.AudioStats
	sampleRate := 16000

	if strings.Contains(contentType, "application/octet-stream") || strings.Contains(contentType, "audio/") || strings.Contains(contentType, "raw") {
		rawBytes, err := io.ReadAll(r.Body)
		if err != nil || len(rawBytes) < 3200 {
			d.writeError(w, http.StatusBadRequest, "valid PCM audio stream required (minimum 100ms)")
			return
		}
		decoded, isSilent, decStats, err := shazam.DecodeAudioBytesTo16kMono(rawBytes, 16000)
		if err != nil {
			d.writeError(w, http.StatusBadRequest, "failed decoding audio stream: "+err.Error())
			return
		}
		if isSilent {
			d.writeJSON(w, http.StatusOK, map[string]any{
				"matched": false,
				"reason":  "mic_muted",
				"message": "Microphone returned silent audio (0 signal). Please check microphone permission or move closer.",
				"rms":     decStats.ACRMS,
			})
			return
		}
		samples = decoded
		stats = decStats
	} else {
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
			d.writeError(w, http.StatusBadRequest, "failed decoding request payload: "+err.Error())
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
			res, err := d.shazamClient.RecognizeSignature(r.Context(), &shazam.SignaturePayload{
				DurationMs: dur,
				Base64URI:  req.SignatureURI,
			})
			if err != nil {
				d.writeJSON(w, http.StatusOK, map[string]any{
					"matched": false,
					"reason":  "upstream_error",
					"error":   err.Error(),
				})
				return
			}
			d.writeJSON(w, http.StatusOK, res)
			return
		}

		b64 := req.PCMBase64
		if b64 == "" {
			b64 = req.PCMData
		}
		if len(req.Samples) > 0 {
			if sampleRate != 16000 {
				req.Samples = shazam.ResampleTo16kHz(req.Samples, sampleRate)
				sampleRate = 16000
			}
			cond, decStats := shazam.ConditionSamplesS16LE(req.Samples)
			if decStats.IsDigitalSilence {
				d.writeJSON(w, http.StatusOK, map[string]any{
					"matched": false,
					"reason":  "mic_muted",
					"message": "Microphone returned silent audio (0 signal). Please check microphone permission or move closer.",
					"rms":     decStats.ACRMS,
				})
				return
			}
			samples = cond
			stats = decStats
		} else if b64 != "" {
			rawBytes, err := base64.StdEncoding.DecodeString(b64)
			if err != nil || len(rawBytes) < 3200 {
				d.writeError(w, http.StatusBadRequest, "invalid base64 PCM payload")
				return
			}
			decoded, isSilent, decStats, err := shazam.DecodeAudioBytesTo16kMono(rawBytes, sampleRate)
			if err != nil {
				d.writeError(w, http.StatusBadRequest, "failed decoding base64 PCM payload: "+err.Error())
				return
			}
			if isSilent {
				d.writeJSON(w, http.StatusOK, map[string]any{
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
		d.writeJSON(w, http.StatusOK, map[string]any{
			"matched": false,
			"reason":  "no_samples",
			"message": "No valid audio samples extracted.",
		})
		return
	}

	res, cmap, recStats, err := d.shazamClient.RecognizePCM(r.Context(), samples, sampleRate)
	if recStats.SampleCount > 0 {
		stats = recStats
	}
	peakCount := 0
	if cmap != nil {
		peakCount = len(cmap.Peaks)
	}
	if err != nil {
		d.writeJSON(w, http.StatusOK, map[string]any{
			"matched":    false,
			"reason":     "upstream_error",
			"peak_count": peakCount,
			"rms":        stats.ACRMS,
			"message":    "Could not reach Shazam recognition service. Check your internet connection.",
			"error":      err.Error(),
		})
		return
	}

	if res == nil || !res.Matched {
		d.writeJSON(w, http.StatusOK, map[string]any{
			"matched":     false,
			"reason":      "no_match",
			"peak_count":  peakCount,
			"rms":         stats.ACRMS,
			"duration_ms": stats.DurationMs,
			"message":     "Audio captured clearly, no Shazam song match yet. Keep holding near the music, or tap the Mic icon to search spoken/sung lyrics.",
		})
		return
	}

	resolvedID := res.TrackID
	var variants []map[string]any
	resolution := ai.DeduceCanonicalOriginal(res.Title, res.Artist)
	variants = append(variants, map[string]any{
		"id":              res.TrackID,
		"title":           res.Title,
		"artist":          res.Artist,
		"album":           res.Album,
		"cover_url":       res.CoverArtURL,
		"thumbnail_url":   res.CoverArtURL,
		"badge":           "Acoustic Radar Match",
		"relevance_label": "Acoustic Radar Match",
		"confidence":      0.96,
		"match_source":    "shazam",
		"is_original":     !resolution.IsRemixOrCover,
		"is_radar_match":  true,
		"source":          "shazam",
	})

	if d.ytClient != nil {
		q := strings.TrimSpace(fmt.Sprintf("%s %s", res.Title, res.Artist))
		if tracks, tErr := d.ytClient.SearchMusic(r.Context(), q, "songs"); tErr == nil && len(tracks) > 0 {
			for _, t := range tracks {
				if ytmusic.IsValidYouTubeVideoID(t.ID) {
					resolvedID = t.ID
					variants[0]["id"] = t.ID
					break
				}
			}
		}
	}

	d.writeJSON(w, http.StatusOK, map[string]any{
		"matched":         true,
		"early_exit":      stats.DurationMs < 6000,
		"duration_ms":     stats.DurationMs,
		"confidence":      0.96,
		"track_id":        resolvedID,
		"id":              resolvedID,
		"shazam_key":      res.TrackID,
		"title":           res.Title,
		"artist":          res.Artist,
		"album":           res.Album,
		"cover_art_url":   res.CoverArtURL,
		"cover_url":       res.CoverArtURL,
		"thumbnail":       res.CoverArtURL,
		"shazam_url":      res.ShazamURL,
		"apple_music_url": res.AppleMusicURL,
		"spotify_url":     res.SpotifyURL,
		"youtube_url":     res.YouTubeURL,
		"latency_ms":      res.LatencyMs,
		"source":          res.Source,
		"variants":        variants,
		"candidates":      variants,
	})
}

// HandleShazamRecognize serves POST /api/v1/shazam/recognize.
func (d *Daemon) HandleShazamRecognize(w http.ResponseWriter, r *http.Request) {
	d.HandleShazamIdentify(w, r)
}
