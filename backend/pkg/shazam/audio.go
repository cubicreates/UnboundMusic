/*
 * Package: shazam
 * File: audio.go
 * Purpose: Audio decoding, multi-channel mono downmix, 16kHz resampling, DC-offset removal, and adaptive AGC conditioning.
 * Subsystem: Shazam Audio Recognition
 * Concurrency: Pure functions with zero shared mutable state.
 */

package shazam

import (
	"encoding/binary"
	"fmt"
	"math"
)

// AudioStats summarizes signal diagnostics before/after conditioning.
type AudioStats struct {
	SampleRate       int     `json:"sample_rate"`
	SampleCount      int     `json:"sample_count"`
	DurationMs       int64   `json:"duration_ms"`
	DCMean           float64 `json:"dc_mean"`
	ACPeak           float64 `json:"ac_peak"`
	ACRMS            float64 `json:"ac_rms"`
	AppliedGain      float64 `json:"applied_gain"`
	IsDigitalSilence bool    `json:"is_digital_silence"`
}

// DecodeAudioBytesTo16kMono decodes a RIFF/WAVE container (PCM 8/16/24/32-bit or IEEE float 32-bit,
// any channel count & sample rate) or raw little-endian 16-bit mono PCM bytes, downmixes to mono,
// resamples to 16,000 Hz, and computes signal statistics.
func DecodeAudioBytesTo16kMono(raw []byte, defaultSampleRate int) ([]float32, bool, AudioStats, error) {
	if defaultSampleRate <= 0 {
		defaultSampleRate = 16000
	}
	if len(raw) < 2 {
		return nil, true, AudioStats{SampleRate: 16000, IsDigitalSilence: true}, fmt.Errorf("audio buffer too short (%d bytes)", len(raw))
	}

	var samples []float32
	srcRate := defaultSampleRate

	if len(raw) >= 12 && string(raw[0:4]) == "RIFF" && string(raw[8:12]) == "WAVE" {
		wavSamples, wavRate, err := parseWAVToMonoFloat32(raw)
		if err != nil {
			return nil, true, AudioStats{SampleRate: 16000, IsDigitalSilence: true}, err
		}
		samples = wavSamples
		srcRate = wavRate
	} else {
		numSamples := len(raw) / 2
		samples = make([]float32, numSamples)
		for i := 0; i < numSamples; i++ {
			s := int16(binary.LittleEndian.Uint16(raw[i*2 : i*2+2]))
			samples[i] = float32(s)
		}
	}

	if srcRate != 16000 && len(samples) > 1 {
		samples = ResampleTo16kHz(samples, srcRate)
	}

	conditioned, stats := ConditionSamplesS16LE(samples)
	return conditioned, stats.IsDigitalSilence, stats, nil
}

func parseWAVToMonoFloat32(raw []byte) ([]float32, int, error) {
	offset := 12
	var (
		foundFmt      bool
		audioFormat   uint16
		numChannels   uint16
		sampleRate    uint32
		bitsPerSample uint16
		dataPayload   []byte
	)

	for offset+8 <= len(raw) {
		chunkID := string(raw[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(raw[offset+4 : offset+8]))
		offset += 8
		if chunkSize < 0 || offset+chunkSize > len(raw) {
			chunkSize = len(raw) - offset
		}
		chunkData := raw[offset : offset+chunkSize]

		switch chunkID {
		case "fmt ":
			if len(chunkData) < 16 {
				return nil, 0, fmt.Errorf("invalid WAV fmt chunk (%d bytes)", len(chunkData))
			}
			audioFormat = binary.LittleEndian.Uint16(chunkData[0:2])
			numChannels = binary.LittleEndian.Uint16(chunkData[2:4])
			sampleRate = binary.LittleEndian.Uint32(chunkData[4:8])
			bitsPerSample = binary.LittleEndian.Uint16(chunkData[14:16])
			foundFmt = true
		case "data":
			dataPayload = chunkData
		}

		offset += chunkSize
		if chunkSize%2 == 1 && offset < len(raw) {
			offset++ // RIFF word alignment
		}
	}

	if !foundFmt {
		return nil, 0, fmt.Errorf("WAV missing fmt chunk")
	}
	if len(dataPayload) == 0 {
		return nil, 0, fmt.Errorf("WAV missing data chunk")
	}
	if numChannels == 0 {
		numChannels = 1
	}
	if sampleRate == 0 {
		sampleRate = 16000
	}
	if audioFormat != 1 && audioFormat != 3 && audioFormat != 0xFFFE {
		return nil, 0, fmt.Errorf("unsupported WAV audio format: %d", audioFormat)
	}

	bytesPerSample := int(bitsPerSample / 8)
	if bytesPerSample <= 0 {
		return nil, 0, fmt.Errorf("invalid WAV bitsPerSample: %d", bitsPerSample)
	}
	frameSize := bytesPerSample * int(numChannels)
	numFrames := len(dataPayload) / frameSize
	if numFrames == 0 {
		return nil, 0, fmt.Errorf("WAV contains 0 audio frames")
	}

	// Cap at 45 seconds to keep memory bounded on mobile devices
	maxFrames := int(sampleRate) * 45
	if numFrames > maxFrames {
		numFrames = maxFrames
	}

	out := make([]float32, numFrames)
	chCount := float64(numChannels)

	for f := 0; f < numFrames; f++ {
		frameOff := f * frameSize
		var sum float64
		for ch := 0; ch < int(numChannels); ch++ {
			sOff := frameOff + ch*bytesPerSample
			var val float64
			switch {
			case audioFormat == 3 && bitsPerSample == 32:
				bits := binary.LittleEndian.Uint32(dataPayload[sOff : sOff+4])
				val = float64(math.Float32frombits(bits)) * 32767.0
			case bitsPerSample == 8:
				// 8-bit PCM WAV is unsigned [0..255] centered at 128
				val = (float64(dataPayload[sOff]) - 128.0) * 256.0
			case bitsPerSample == 16:
				val = float64(int16(binary.LittleEndian.Uint16(dataPayload[sOff : sOff+2])))
			case bitsPerSample == 24:
				v := int32(dataPayload[sOff]) | (int32(dataPayload[sOff+1]) << 8) | (int32(dataPayload[sOff+2]) << 16)
				if v&0x800000 != 0 {
					v |= ^0xFFFFFF
				}
				val = float64(v) / 256.0
			case bitsPerSample == 32:
				v := int32(binary.LittleEndian.Uint32(dataPayload[sOff : sOff+4]))
				val = float64(v) / 65536.0
			}
			sum += val
		}
		out[f] = float32(sum / chCount)
	}

	return out, int(sampleRate), nil
}

// ResampleTo16kHz resamples mono audio from srcRate to 16000 Hz using anti-aliased
// windowed interpolation (when downsampling) or linear interpolation.
func ResampleTo16kHz(samples []float32, srcRate int) []float32 {
	if srcRate <= 0 || srcRate == 16000 || len(samples) < 2 {
		return samples
	}

	const dstRate = 16000.0
	ratio := float64(srcRate) / dstRate
	outLen := int(math.Floor(float64(len(samples)) / ratio))
	if outLen < 1 {
		return samples
	}

	out := make([]float32, outLen)
	if ratio > 1.05 {
		// Downsampling: apply a compact triangular anti-aliasing filter over the source neighborhood
		halfWin := int(math.Ceil(ratio))
		for i := 0; i < outLen; i++ {
			center := float64(i) * ratio
			start := int(math.Floor(center)) - halfWin + 1
			end := int(math.Floor(center)) + halfWin
			if start < 0 {
				start = 0
			}
			if end >= len(samples) {
				end = len(samples) - 1
			}
			var weightedSum, weightTotal float64
			for j := start; j <= end; j++ {
				dist := math.Abs(float64(j)-center) / ratio
				if dist < 1.0 {
					w := 1.0 - dist
					weightedSum += float64(samples[j]) * w
					weightTotal += w
				}
			}
			if weightTotal > 0 {
				out[i] = float32(weightedSum / weightTotal)
			}
		}
		return out
	}

	// Upsampling: linear interpolation
	for i := 0; i < outLen; i++ {
		pos := float64(i) * ratio
		idx0 := int(pos)
		idx1 := idx0 + 1
		if idx1 >= len(samples) {
			out[i] = samples[len(samples)-1]
			continue
		}
		frac := float32(pos - float64(idx0))
		out[i] = samples[idx0]*(1.0-frac) + samples[idx1]*frac
	}
	return out
}

// ConditionSamplesS16LE scales normalized floats if needed, strips hardware DC offset,
// detects true digital silence, and applies adaptive AGC with soft-knee limiting so even
// quiet or unamplified Android microphone captures reach Shazam's s16le operating range.
func ConditionSamplesS16LE(samples []float32) ([]float32, AudioStats) {
	stats := AudioStats{
		SampleRate:  16000,
		SampleCount: len(samples),
		DurationMs:  int64((float64(len(samples)) / 16000.0) * 1000.0),
		AppliedGain: 1.0,
	}
	if len(samples) == 0 {
		stats.IsDigitalSilence = true
		return nil, stats
	}

	// 1. Detect float [-1.0, 1.0] normalized buffers vs int16 [-32768, 32767]
	var maxRawAbs float64
	for _, s := range samples {
		a := math.Abs(float64(s))
		if a > maxRawAbs {
			maxRawAbs = a
		}
	}
	scale := 1.0
	if maxRawAbs > 0 && maxRawAbs <= 1.0 {
		scale = 32767.0
	}

	// 2. Compute DC mean to remove microphone bias
	var sum float64
	for _, s := range samples {
		sum += float64(s) * scale
	}
	mean := sum / float64(len(samples))
	stats.DCMean = mean

	// 3. Remove DC offset and measure true AC peak & AC RMS
	centered := make([]float32, len(samples))
	var acPeak float64
	var sumSq float64
	for i, s := range samples {
		v := float64(s)*scale - mean
		centered[i] = float32(v)
		a := math.Abs(v)
		if a > acPeak {
			acPeak = a
		}
		sumSq += v * v
	}
	acRMS := math.Sqrt(sumSq / float64(len(samples)))
	stats.ACPeak = acPeak
	stats.ACRMS = acRMS

	// Digital silence only if there is essentially zero AC variation
	if acPeak < 0.5 && acRMS < 0.1 {
		stats.IsDigitalSilence = true
		return centered, stats
	}

	// 4. Adaptive AGC targeting RMS ~4500 (ideal for Shazam's 1/64 threshold)
	// Allow up to 2000x gain so even raw UNPROCESSED mic captures (±5..±20) work cleanly.
	const targetRMS = 4500.0
	if acRMS < targetRMS || acPeak < 14000.0 {
		gain := targetRMS / math.Max(acRMS, 0.25)
		if acPeak > 0 {
			peakCeilingGain := 28000.0 / acPeak
			if peakCeilingGain < gain && acRMS > 200.0 {
				// Blend RMS and peak gain when dynamic range is already healthy
				gain = (gain + peakCeilingGain) * 0.5
			}
		}
		if gain > 2000.0 {
			gain = 2000.0
		}
		if gain > 1.05 {
			stats.AppliedGain = gain
			for i, v := range centered {
				amplified := float64(v) * gain
				// Soft-knee limiter above 24000 to prevent harsh harmonic clipping on transients
				if amplified > 24000.0 {
					amplified = 24000.0 + 8767.0*math.Tanh((amplified-24000.0)/16000.0)
				} else if amplified < -24000.0 {
					amplified = -24000.0 + 8767.0*math.Tanh((amplified+24000.0)/16000.0)
				}
				if amplified > 32767.0 {
					amplified = 32767.0
				} else if amplified < -32768.0 {
					amplified = -32768.0
				}
				centered[i] = float32(amplified)
			}
		}
	}

	return centered, stats
}
