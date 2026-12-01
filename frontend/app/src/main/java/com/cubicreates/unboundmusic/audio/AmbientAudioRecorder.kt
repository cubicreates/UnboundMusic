/*
 * Package: com.cubicreates.unboundmusic.audio
 * File: AmbientAudioRecorder.kt
 * Purpose: Captures raw 16kHz 16-bit Mono PCM ambient microphone audio for Shazam acoustic recognition,
 *          verifying live non-zero microphone signal across calibrated audio sources and emitting
 *          real-time DC-removed normalized audio amplitude for interactive waveform visualizers.
 * Subsystem: Audio DSP & Ambient Recognition
 * Concurrency: Thread-safe asynchronous capture on Dispatchers.IO.
 */

package com.cubicreates.unboundmusic.audio

import android.annotation.SuppressLint
import android.media.AudioFormat
import android.media.AudioRecord
import android.media.MediaRecorder
import android.os.Build
import android.util.Log
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.ByteArrayOutputStream
import kotlin.coroutines.coroutineContext
import kotlin.math.abs
import kotlin.math.sqrt

object AmbientAudioRecorder {

    private const val TAG = "AmbientAudioRecorder"
    const val SAMPLE_RATE = 16000
    private const val CHANNEL_CONFIG = AudioFormat.CHANNEL_IN_MONO
    private const val AUDIO_FORMAT = AudioFormat.ENCODING_PCM_16BIT
    private const val PROBE_BYTES = 6400 // 200ms @ 16kHz 16-bit mono

    private val _audioAmplitude = MutableStateFlow(0f)
    val audioAmplitude: StateFlow<Float> = _audioAmplitude.asStateFlow()

    private val isCancelledOrStopped = java.util.concurrent.atomic.AtomicBoolean(false)

    private data class VerifiedRecorder(
        val record: AudioRecord,
        val source: Int,
        val initialPcm: ByteArray
    )

    /**
     * Signals active recording to stop immediately and finalize captured PCM bytes.
     */
    fun stopRecording() {
        isCancelledOrStopped.set(true)
    }

    /**
     * Opens an [AudioRecord] using calibrated microphone sources (`MIC` -> `CAMCORDER` -> `VOICE_RECOGNITION`
     * -> `DEFAULT`, with `UNPROCESSED` only as last resort) and probes ~200ms of live samples to ensure
     * the OEM audio HAL is actually delivering non-zero AC samples.
     */
    @SuppressLint("MissingPermission")
    private fun openVerifiedAudioRecord(bufferSize: Int): VerifiedRecorder? {
        val sources = buildList {
            add(MediaRecorder.AudioSource.MIC)
            add(MediaRecorder.AudioSource.CAMCORDER)
            add(MediaRecorder.AudioSource.VOICE_RECOGNITION)
            add(MediaRecorder.AudioSource.DEFAULT)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
                add(MediaRecorder.AudioSource.UNPROCESSED)
            }
        }

        var fallbackRecord: AudioRecord? = null
        var fallbackSource = MediaRecorder.AudioSource.MIC
        var fallbackBytes = ByteArray(0)

        for (source in sources) {
            var candidate: AudioRecord? = null
            try {
                val record = AudioRecord(
                    source,
                    SAMPLE_RATE,
                    CHANNEL_CONFIG,
                    AUDIO_FORMAT,
                    bufferSize
                )
                if (record.state != AudioRecord.STATE_INITIALIZED) {
                    record.release()
                    continue
                }
                candidate = record
                record.startRecording()

                val probeBuf = ByteArray(PROBE_BYTES)
                var probeRead = 0
                var attempts = 0
                while (probeRead < PROBE_BYTES && attempts < 8 && !isCancelledOrStopped.get()) {
                    val n = record.read(probeBuf, probeRead, PROBE_BYTES - probeRead)
                    if (n > 0) {
                        probeRead += n
                    } else if (n < 0) {
                        Log.w(TAG, "AudioSource $source probe read error: $n")
                        break
                    }
                    attempts++
                }

                if (probeRead <= 0) {
                    releaseQuietly(record)
                    continue
                }

                val trimmedProbe = probeBuf.copyOf(probeRead)
                val (acPeak, _) = measureAcStats(trimmedProbe, probeRead)
                Log.i(TAG, "Probed AudioSource $source: bytes=$probeRead, acPeak=$acPeak")

                if (acPeak > 0) {
                    if (fallbackRecord != null) {
                        releaseQuietly(fallbackRecord)
                    }
                    return VerifiedRecorder(record, source, trimmedProbe)
                }

                if (fallbackRecord == null) {
                    fallbackRecord = record
                    fallbackSource = source
                    fallbackBytes = trimmedProbe
                } else {
                    releaseQuietly(record)
                }
            } catch (e: Exception) {
                Log.w(TAG, "AudioSource $source init/probe failed: ${e.message}")
                if (candidate != null && candidate != fallbackRecord) {
                    releaseQuietly(candidate)
                }
            }
        }

        return fallbackRecord?.let { VerifiedRecorder(it, fallbackSource, fallbackBytes) }
    }

    private fun releaseQuietly(record: AudioRecord?) {
        try {
            if (record?.recordingState == AudioRecord.RECORDSTATE_RECORDING) {
                record.stop()
            }
            record?.release()
        } catch (re: Exception) {
            Log.w(TAG, "Error releasing AudioRecord: ${re.message}")
        }
    }

    /**
     * Computes DC-removed AC peak and AC RMS from little-endian 16-bit PCM bytes.
     */
    private fun measureAcStats(buffer: ByteArray, length: Int): Pair<Int, Double> {
        val sampleCount = length / 2
        if (sampleCount <= 0) return 0 to 0.0

        var sum = 0L
        for (i in 0 until sampleCount * 2 step 2) {
            val sample = ((buffer[i + 1].toInt() shl 8) or (buffer[i].toInt() and 0xFF)).toShort()
            sum += sample.toInt()
        }
        val mean = sum.toDouble() / sampleCount

        var acPeak = 0
        var sumSquares = 0.0
        for (i in 0 until sampleCount * 2 step 2) {
            val sample = ((buffer[i + 1].toInt() shl 8) or (buffer[i].toInt() and 0xFF)).toShort()
            val ac = sample.toDouble() - mean
            val a = abs(ac).toInt()
            if (a > acPeak) acPeak = a
            sumSquares += ac * ac
        }
        val acRms = sqrt(sumSquares / sampleCount)
        return acPeak to acRms
    }

    private fun updateWaveformAmplitude(buffer: ByteArray, length: Int): Int {
        val (acPeak, acRms) = measureAcStats(buffer, length)
        val normalizedAmp = sqrt((acRms / 3500.0).coerceIn(0.0, 1.0)).toFloat()
        _audioAmplitude.value = normalizedAmp
        return acPeak
    }

    /**
     * Records up to [durationMs] of ambient audio from the device microphone at 16,000 Hz 16-bit Mono.
     * Can be stopped at any time via [stopRecording] to send captured audio immediately.
     */
    @SuppressLint("MissingPermission")
    suspend fun recordPcm(durationMs: Int = 5000): ByteArray? = withContext(Dispatchers.IO) {
        isCancelledOrStopped.set(false)
        val minBufferSize = AudioRecord.getMinBufferSize(SAMPLE_RATE, CHANNEL_CONFIG, AUDIO_FORMAT)
        if (minBufferSize <= 0) {
            Log.e(TAG, "Invalid minBufferSize: $minBufferSize")
            return@withContext null
        }

        val bufferSize = maxOf(minBufferSize * 2, 8192)
        var verified: VerifiedRecorder? = null

        try {
            verified = openVerifiedAudioRecord(bufferSize)
            if (verified == null) {
                Log.e(TAG, "AudioRecord failed to initialize across all available sources")
                return@withContext null
            }

            val audioRecord = verified.record
            val outputStream = ByteArrayOutputStream()
            val targetBytes = (SAMPLE_RATE * 2L * durationMs / 1000).toInt()
            var totalRead = 0
            var overallPeak = 0

            if (verified.initialPcm.isNotEmpty()) {
                outputStream.write(verified.initialPcm)
                totalRead += verified.initialPcm.size
                val probePeak = updateWaveformAmplitude(verified.initialPcm, verified.initialPcm.size)
                if (probePeak > overallPeak) overallPeak = probePeak
            }

            Log.i(TAG, "Started ambient capture ($durationMs ms target, source=${verified.source}, 16kHz PCM)")
            val buffer = ByteArray(bufferSize)

            while (coroutineContext.isActive && totalRead < targetBytes && !isCancelledOrStopped.get()) {
                val toRead = minOf(buffer.size, targetBytes - totalRead)
                val read = audioRecord.read(buffer, 0, toRead)
                if (read > 0) {
                    outputStream.write(buffer, 0, read)
                    totalRead += read
                    val chunkPeak = updateWaveformAmplitude(buffer, read)
                    if (chunkPeak > overallPeak) overallPeak = chunkPeak
                } else if (read < 0) {
                    Log.e(TAG, "AudioRecord read error: $read")
                    break
                }
            }

            Log.i(TAG, "Microphone capture completed: $totalRead bytes, overallAcPeak=$overallPeak (source=${verified.source})")
            if (totalRead < 9600) {
                Log.w(TAG, "Captured audio sample is too short ($totalRead bytes < 0.3s)")
                return@withContext null
            }
            return@withContext outputStream.toByteArray()
        } catch (e: Exception) {
            Log.e(TAG, "Failed capturing ambient audio: ${e.message}", e)
            return@withContext null
        } finally {
            _audioAmplitude.value = 0f
            releaseQuietly(verified?.record)
        }
    }

    /**
     * Incrementally streams ambient audio from the microphone at 16,000 Hz 16-bit Mono.
     * Evaluates audio at progressive milestones (e.g., 3.2s, 5.5s, 8.5s, 12.0s) via [onCheckpoint]
     * in a non-blocking asynchronous coroutine so the microphone read loop NEVER drops audio frames.
     */
    @SuppressLint("MissingPermission")
    suspend fun streamPcm(
        maxDurationMs: Int = 12000,
        checkpointIntervalsMs: List<Int> = listOf(3200, 5500, 8500, 12000),
        onCheckpoint: suspend (cumulativePcm: ByteArray, isFinal: Boolean) -> Boolean
    ): Boolean = withContext(Dispatchers.IO) {
        isCancelledOrStopped.set(false)
        val minBufferSize = AudioRecord.getMinBufferSize(SAMPLE_RATE, CHANNEL_CONFIG, AUDIO_FORMAT)
        if (minBufferSize <= 0) {
            Log.e(TAG, "Invalid minBufferSize: $minBufferSize")
            return@withContext false
        }

        val bufferSize = maxOf(minBufferSize * 2, 8192)
        var verified: VerifiedRecorder? = null

        try {
            verified = openVerifiedAudioRecord(bufferSize)
            if (verified == null) {
                Log.e(TAG, "AudioRecord failed to initialize across all available sources")
                return@withContext false
            }

            val audioRecord = verified.record
            val outputStream = ByteArrayOutputStream()
            val streamLock = Any()
            val maxBytes = (SAMPLE_RATE * 2L * maxDurationMs / 1000).toInt()
            var totalRead = 0

            if (verified.initialPcm.isNotEmpty()) {
                synchronized(streamLock) {
                    outputStream.write(verified.initialPcm)
                }
                totalRead += verified.initialPcm.size
                updateWaveformAmplitude(verified.initialPcm, verified.initialPcm.size)
            }

            Log.i(TAG, "Started progressive streaming capture (source=${verified.source}, maxDuration=$maxDurationMs ms)")

            val buffer = ByteArray(bufferSize)
            var checkpointIdx = 0
            val matchFound = java.util.concurrent.atomic.AtomicBoolean(false)
            val isEvaluating = java.util.concurrent.atomic.AtomicBoolean(false)
            var lastEvaluatedBytes = 0
            var finalCheckpointEvaluated = false

            coroutineScope {
                while (coroutineContext.isActive && totalRead < maxBytes && !isCancelledOrStopped.get() && !matchFound.get()) {
                    val toRead = minOf(buffer.size, maxBytes - totalRead)
                    val read = audioRecord.read(buffer, 0, toRead)
                    if (read > 0) {
                        synchronized(streamLock) {
                            outputStream.write(buffer, 0, read)
                        }
                        totalRead += read
                        updateWaveformAmplitude(buffer, read)

                        val elapsedMs = (totalRead * 1000L / (SAMPLE_RATE * 2)).toInt()
                        if (checkpointIdx < checkpointIntervalsMs.size && elapsedMs >= checkpointIntervalsMs[checkpointIdx]) {
                            val isLast = (checkpointIdx == checkpointIntervalsMs.lastIndex) || elapsedMs >= maxDurationMs
                            checkpointIdx++

                            if (!isEvaluating.get()) {
                                val pcmSnapshot = synchronized(streamLock) { outputStream.toByteArray() }
                                if (pcmSnapshot.size >= 32000) { // at least 1.0s
                                    isEvaluating.set(true)
                                    launch {
                                        try {
                                            lastEvaluatedBytes = pcmSnapshot.size
                                            if (isLast) {
                                                finalCheckpointEvaluated = true
                                            }
                                            val matched = onCheckpoint(pcmSnapshot, isLast)
                                            if (matched) {
                                                Log.i(TAG, "Early acoustic match achieved at $elapsedMs ms! Stopping microphone.")
                                                matchFound.set(true)
                                                isCancelledOrStopped.set(true)
                                            }
                                        } catch (e: Exception) {
                                            Log.w(TAG, "Checkpoint evaluation error: ${e.message}")
                                        } finally {
                                            isEvaluating.set(false)
                                        }
                                    }
                                }
                            }
                        }
                    } else if (read < 0) {
                        Log.e(TAG, "AudioRecord read error: $read")
                        break
                    }
                }
            }

            if (matchFound.get()) {
                return@withContext true
            }

            val finalPcm = synchronized(streamLock) { outputStream.toByteArray() }
            if (finalPcm.size >= 9600 && (!finalCheckpointEvaluated || (finalPcm.size - lastEvaluatedBytes) >= 9600)) {
                Log.i(TAG, "Evaluating final audio capture (${finalPcm.size} bytes, ${(finalPcm.size * 1000L / (SAMPLE_RATE * 2))} ms)")
                return@withContext onCheckpoint(finalPcm, true)
            }
            return@withContext false
        } catch (e: Exception) {
            Log.e(TAG, "Progressive stream audio capture failed: ${e.message}", e)
            return@withContext false
        } finally {
            _audioAmplitude.value = 0f
            releaseQuietly(verified?.record)
        }
    }
}
