package com.coresound.source

import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioTrack
import android.util.Log
import org.json.JSONObject
import java.io.BufferedOutputStream
import java.io.OutputStream
import java.net.InetSocketAddress
import java.net.Socket

/**
 * Follows another device: probes its clock, maps source timestamps onto the
 * local monotonic clock and writes PCM into an AudioTrack at the right instant.
 * Mirrors core/sink.go, but only handles the decoder-free pcm_s16le stream.
 */
class Follower(
    private val hostAddr: String,
    private val hostPort: Int,
    private val deviceId: String,
    private val deviceName: String,
    private val onLog: (String) -> Unit,
) {
    private class Item(val playAtUs: Long, val samples: ShortArray)

    @Volatile private var running = false
    private var socket: Socket? = null
    private var out: OutputStream? = null
    private val writeLock = Any()

    private val queue = ArrayList<Item>()
    private val queueLock = java.util.concurrent.locks.ReentrantLock()
    private val queueCond = queueLock.newCondition()

    private var track: AudioTrack? = null
    @Volatile private var outLatUs = 0L
    @Volatile private var writtenFrames = 0L
    private var writer: Thread? = null
    private var prober: Thread? = null

    // Clock estimate: offset(server - client) as a line in local time.
    private val samples = ArrayList<Pair<Long, Long>>() // (clientMidUs, offsetUs)
    @Volatile private var offsetBase = 0.0
    @Volatile private var offsetSlope = 0.0
    @Volatile private var offsetRefUs = 0L
    @Volatile private var synced = false

    private val probes = HashMap<Long, Long>()
    private var probeSeq = 0L
    private var generation = 0L
    // Taken from the source's stream_start so every follower in the room uses
    // exactly the same deadline and tolerance; a per-device value would tear
    // them apart. Both may be changed at runtime by the source's adaptive loop.
    @Volatile private var leadUs = 30_000L
    @Volatile private var dropUs = 60_000L
    @Volatile private var lagUs = 0L

    // Best sample of the current 8-probe burst; feeding the filter one good
    // sample per burst keeps the fit stable instead of chasing every jitter.
    private var burstCount = 0
    private var burstBestErr = Long.MAX_VALUE
    private var burstBestT = 0L
    private var burstBestMeasurement = 0L

    @Volatile var dropped = 0L
    @Volatile var played = 0L
    @Volatile var stopped = false

    /** Chunks waiting to be played. */
    val queueDepth: Int
        get() = queueLock.lock().let {
            try {
                queue.size
            } finally {
                queueLock.unlock()
            }
        }

    fun run() {
        // Direct address first; if the LAN isolates clients, fall back to the
        // loopback alias of the same port, which is what `adb reverse` exposes.
        val candidates = ArrayList<Pair<String, Int>>()
        candidates.add(hostAddr to hostPort)
        if (hostAddr != "127.0.0.1") candidates.add("127.0.0.1" to hostPort)

        var idx = 0
        while (!stopped) {
            val (h, p) = candidates[idx % candidates.size]
            try {
                runOnce(h, p)
            } catch (e: Exception) {
                if (stopped) return
                onLog("连不上 $h:$p：${e.message}")
            }
            if (stopped) return
            idx++
            try {
                Thread.sleep(500)
            } catch (_: InterruptedException) {
                return
            }
        }
    }

    private fun runOnce(h: String, p: Int) {
        val s = Socket()
        s.connect(InetSocketAddress(h, p), 3000)
        s.tcpNoDelay = true
        socket = s
        out = BufferedOutputStream(s.getOutputStream())
        running = true

        sendControl("hello", JSONObject().apply {
            put("device_id", deviceId)
            put("name", deviceName)
            put("roles", org.json.JSONArray().put("sink"))
        })

        writer = Thread { writerLoop() }.also { it.start() }
        prober = Thread { probeLoop() }.also { it.start() }
        Thread { statsLoop() }.start()

        val reader = FrameReader(s.getInputStream())
        while (running && !stopped) {
            val frame = reader.next() ?: break
            val (kind, payload) = frame
            when (kind) {
                Wire.FRAME_CONTROL -> handleControl(payload)
                Wire.FRAME_AUDIO -> handleAudio(payload)
            }
        }
        running = false
        try {
            s.close()
        } catch (_: Exception) {
        }
        onLog("connection to $h:$p closed")
    }

    fun stop() {
        stopped = true
        running = false
        try {
            socket?.close()
        } catch (_: Exception) {
        }
        socket = null
        writer?.interrupt()
        prober?.interrupt()
        queueLock.lock()
        try {
            queue.clear()
            queueCond.signalAll()
        } finally {
            queueLock.unlock()
        }
        try {
            track?.stop()
            track?.release()
        } catch (_: Exception) {
        }
        track = null
    }

    private fun sendControl(type: String, payload: JSONObject) {
        val o = out ?: return
        val env = JSONObject().apply {
            put("type", type)
            put("payload", payload)
        }.toString().toByteArray(Charsets.UTF_8)
        synchronized(writeLock) {
            try {
                Wire.writeFrame(o, Wire.FRAME_CONTROL, env)
            } catch (e: Exception) {
                running = false
            }
        }
    }

    private fun handleControl(payload: ByteArray) {
        val env = try {
            JSONObject(String(payload, Charsets.UTF_8))
        } catch (e: Exception) {
            return
        }
        when (env.optString("type")) {
            "time_probe" -> {
                val p = env.optJSONObject("payload") ?: return
                val seq = p.optLong("seq")
                val t0 = synchronized(probes) { probes.remove(seq) } ?: return
                val t3 = Clock.nowUs()
                val t1 = p.optLong("t1")
                val t2 = p.optLong("t2")
                val measurement = ((t1 - t0) + (t2 - t3)) / 2
                val maxError = ((t3 - t0) - (t2 - t1)) / 2
                updateFilter(t0, measurement, maxError)
            }
            "stream_start" -> {
                val p = env.optJSONObject("payload") ?: return
                val codec = p.optString("codec")
                generation = p.optLong("generation")
                leadUs = p.optLong("lead_ms", 30L) * 1000L
                dropUs = p.optLong("drop_ms", 60L) * 1000L
                if (codec != "pcm_s16le") {
                    onLog("source uses $codec; this build only decodes pcm_s16le")
                    return
                }
                ensureTrack()
                onLog("stream started (${p.optInt("sample_rate")}Hz, lead ${leadUs / 1000}ms, drop ${dropUs / 1000}ms, gen $generation)")
            }
            "stream_stop" -> {
                generation = 0
                synchronized(queueLock) { queue.clear() }
                onLog("stream stopped")
            }
        }
    }

    private fun handleAudio(payload: ByteArray) {
        val chunk = AudioChunk.parse(payload) ?: return
        if (generation != 0L && chunk.generation != generation) return
        if (!synced || track == null) return

        val pcm = ByteArray(chunk.body.size)
        System.arraycopy(chunk.body, 0, pcm, 0, chunk.body.size)
        val samples16 = ShortArray(pcm.size / 2)
        for (i in samples16.indices) {
            samples16[i] = (((pcm[i * 2].toInt() and 0xff) or ((pcm[i * 2 + 1].toInt() and 0xff) shl 8)).toShort())
        }

        val playAt = clientTime(chunk.sourceTsUs) + leadUs - outLatUs
        queueLock.lock()
        try {
            var i = 0
            while (i < queue.size && queue[i].playAtUs <= playAt) i++
            queue.add(i, Item(playAt, samples16))
            queueCond.signalAll()
        } finally {
            queueLock.unlock()
        }
    }

    /** Local-clock instant for a source timestamp. */
    private fun clientTime(sourceTsUs: Long): Long {
        val now = Clock.nowUs()
        val offset = offsetBase + offsetSlope * (now - offsetRefUs)
        return sourceTsUs - offset.toLong()
    }

    private fun updateFilter(t0: Long, measurement: Long, maxError: Long) {
        if (maxError < 1) return
        synchronized(samples) {
            if (maxError < burstBestErr) {
                burstBestErr = maxError
                burstBestT = t0
                burstBestMeasurement = measurement
            }
            burstCount++
            if (burstCount < 8) return
            burstCount = 0
            burstBestErr = Long.MAX_VALUE

            samples.add(burstBestT to burstBestMeasurement)
            if (samples.size > 24) samples.removeAt(0)

            val span = samples.last().first - samples.first().first
            if (samples.size >= 4 && span > 5_000_000L) {
                // Enough history to trust a slope: least squares over time.
                val n = samples.size.toDouble()
                var sx = 0.0
                var sy = 0.0
                var sxx = 0.0
                var sxy = 0.0
                val x0 = samples[0].first
                for ((t, m) in samples) {
                    val x = (t - x0).toDouble() / 1_000_000.0
                    sx += x
                    sy += m.toDouble()
                    sxx += x * x
                    sxy += x * m.toDouble()
                }
                val denom = n * sxx - sx * sx
                val slope = if (denom > 1e-9) (n * sxy - sx * sy) / denom else 0.0
                offsetSlope = slope / 1_000_000.0
                offsetBase = (sy - slope * sx) / n
                offsetRefUs = x0
            } else {
                // Early on the samples span milliseconds; extrapolating a slope
                // from that would explode. Use the plain average instead.
                offsetSlope = 0.0
                offsetBase = samples.takeLast(8).map { it.second }.average()
                offsetRefUs = burstBestT
            }
            val wasSynced = synced
            synced = true
            if (!wasSynced) {
                queueLock.lock()
                try {
                    queue.clear()
                } finally {
                    queueLock.unlock()
                }
            }
        }
    }

    private fun probeLoop() {
        while (running) {
            repeat(8) {
                if (!running) return
                val seq = synchronized(probes) {
                    probeSeq += 1
                    val s = probeSeq
                    probes[s] = Clock.nowUs()
                    s
                }
                sendControl("time_probe", JSONObject().apply {
                    put("seq", seq)
                    put("t0", 0)
                })
                try {
                    Thread.sleep(1)
                } catch (_: InterruptedException) {
                    return
                }
            }
            try {
                Thread.sleep(5_000)
            } catch (_: InterruptedException) {
                return
            }
        }
    }

    private fun statsLoop() {
        while (running) {
            try {
                Thread.sleep(1_000)
            } catch (_: InterruptedException) {
                return
            }
            refreshLatency()
            val size = queueDepth
            Log.i(
                TAG,
                "played=$played dropped=$dropped queue=$size synced=$synced " +
                    "outLat=${outLatUs / 1000}ms lead=${leadUs / 1000}ms drop=${dropUs / 1000}ms"
            )
            sendSinkReport(size)
        }
    }

    /**
     * Reports our playout health back to the source. The source uses this to
     * widen the shared lead/drop window when anyone stutters, and to walk them
     * back down to the 30ms floor once the room has been stable for a while.
     */
    private fun sendSinkReport(queue: Int) {
        sendControl("sink_report", JSONObject().apply {
            put("device_id", deviceId)
            put("played", played)
            put("drops", dropped)
            put("queue", queue)
            put("lag_ms", lagUs / 1000L)
            put("lead_ms", leadUs / 1000L)
        })
    }

    /**
     * Measures how much audio is queued inside AudioTrack but not yet heard.
     * Guessing this from the buffer size puts this device tens of milliseconds
     * off from the others, which is exactly what ruins a room.
     */
    private fun refreshLatency() {
        val t = track ?: return
        try {
            val ts = android.media.AudioTimestamp()
            if (!t.getTimestamp(ts)) return
            val nowNs = System.nanoTime()
            val elapsedNs = (nowNs - ts.nanoTime).coerceAtLeast(0L)
            val playedFrames = ts.framePosition + elapsedNs * 48_000L / 1_000_000_000L
            val queued = (writtenFrames - playedFrames).coerceAtLeast(0L)
            val lat = queued * 1_000_000L / 48_000L
            outLatUs = (outLatUs * 2 + lat) / 3
        } catch (_: Exception) {
        }
    }

    private fun ensureTrack() {
        if (track != null) return
        val minBuffer = AudioTrack.getMinBufferSize(
            48_000,
            AudioFormat.CHANNEL_OUT_STEREO,
            AudioFormat.ENCODING_PCM_16BIT
        )
        // Quality mode ships a wide drop window; use it to pick a deeper
        // AudioTrack buffer. Sync mode keeps it minimal for tight alignment.
        val quality = dropUs >= 150_000L
        val bufferBytes = if (quality) minBuffer * 2 else minBuffer
        val t = AudioTrack.Builder()
            .setAudioAttributes(
                AudioAttributes.Builder()
                    .setUsage(AudioAttributes.USAGE_MEDIA)
                    .setContentType(AudioAttributes.CONTENT_TYPE_MUSIC)
                    .build()
            )
            .setAudioFormat(
                AudioFormat.Builder()
                    .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                    .setSampleRate(48_000)
                    .setChannelMask(AudioFormat.CHANNEL_OUT_STEREO)
                    .build()
            )
            .setBufferSizeInBytes(bufferBytes)
            .setPerformanceMode(AudioTrack.PERFORMANCE_MODE_LOW_LATENCY)
            .setTransferMode(AudioTrack.MODE_STREAM)
            .build()
        t.play()
        track = t
        outLatUs = t.bufferSizeInFrames * 1_000_000L / 48_000L
        Log.i(TAG, "AudioTrack buffer=$bufferBytes initial latency=${outLatUs / 1000}ms")
    }

    private fun writerLoop() {
        while (running) {
            var item: Item? = null
            val now = Clock.nowUs()
            queueLock.lock()
            try {
                if (queue.isEmpty()) {
                    queueCond.await(5, java.util.concurrent.TimeUnit.MILLISECONDS)
                } else if (queue[0].playAtUs <= now + 3_000) {
                    item = queue.removeAt(0)
                } else {
                    queueCond.await(3, java.util.concurrent.TimeUnit.MILLISECONDS)
                }
            } catch (_: InterruptedException) {
                return
            } finally {
                queueLock.unlock()
            }
            val it = item ?: continue
            if (it.playAtUs < now - dropUs) {
                dropped++
                continue
            }
            lagUs = now - it.playAtUs
            val t = track ?: continue
            try {
                t.write(it.samples, 0, it.samples.size)
                writtenFrames += it.samples.size / 2
                played++
            } catch (e: Exception) {
                Log.w(TAG, "write failed: $e")
                return
            }
        }
    }

    companion object {
        private const val TAG = "CoResoundFollower"
    }
}
