package com.coresound.source

import android.util.Log
import org.json.JSONArray
import org.json.JSONObject
import java.io.BufferedOutputStream
import java.io.OutputStream
import java.net.InetSocketAddress
import java.net.ServerSocket
import java.net.Socket
import java.util.concurrent.CopyOnWriteArrayList

/**
 * The TCP side of a device that owns the stream. Mirrors the host role in
 * core/host.go: it answers clock probes and pushes PCM frames to every sink.
 */
class LocalHost(
    private val deviceId: String,
    private val deviceName: String,
    private val preferredPort: Int,
) {
    private class Client(val socket: Socket, val out: OutputStream) {
        val lock = Any()
        @Volatile var closed = false
    }

    private var server: ServerSocket? = null
    private val clients = CopyOnWriteArrayList<Client>()
    @Volatile private var running = false
    private var acceptThread: Thread? = null

    @Volatile var generation = 0L
    @Volatile private var streaming = false
    private var seq = 0L
    private var baseTsUs = 0L
    private var anchored = false
    private var streamStart: ByteArray? = null

    // Shared room timing. The source owns these: it ships them in stream_start
    // and adapts them from follower reports so every device aims at the same
    // deadline. Sync starts at the 30ms floor; quality trades that for slack.
    @Volatile var leadMs = 30
        private set
    @Volatile var dropMs = 60
        private set
    @Volatile private var mode = "sync"

    private val adaptLock = Any()
    private val lastDrops = HashMap<String, Long>()
    private val lastSeen = HashMap<String, Long>()
    private var stableSinceMs = 0L

    var port: Int = preferredPort
        private set

    /** How many sinks are attached right now. */
    val clientCount: Int get() = clients.size

    fun start() {
        val srv = try {
            ServerSocket(preferredPort)
        } catch (e: Exception) {
            Log.w(TAG, "port $preferredPort busy, using ephemeral port")
            ServerSocket(0)
        }
        srv.reuseAddress = true
        server = srv
        port = srv.localPort
        running = true
        acceptThread = Thread { acceptLoop(srv) }.also { it.start() }
        Log.i(TAG, "listening on tcp/$port")
    }

    fun stop() {
        running = false
        stopStream()
        try {
            server?.close()
        } catch (_: Exception) {
        }
        for (c in clients) closeClient(c)
        clients.clear()
        acceptThread?.interrupt()
    }

    private fun acceptLoop(srv: ServerSocket) {
        while (running) {
            val sock = try {
                srv.accept()
            } catch (e: Exception) {
                if (!running) return
                continue
            }
            try {
                sock.tcpNoDelay = true
            } catch (_: Exception) {
            }
            val c = Client(sock, BufferedOutputStream(sock.getOutputStream()))
            clients.add(c)
            Log.i(TAG, "sink connected from ${sock.inetAddress.hostAddress}")
            // Send the format straight away; do not wait for the sink's hello,
            // or a missed message leaves it silent forever.
            val start = streamStart
            if (streaming && start != null) send(c, Wire.FRAME_CONTROL, start)
            Thread { serveClient(c) }.start()
        }
    }

    private fun serveClient(c: Client) {
        val reader = FrameReader(c.socket.getInputStream())
        while (running && !c.closed) {
            val frame = reader.next() ?: break
            val (kind, payload) = frame
            if (kind != Wire.FRAME_CONTROL) continue
            try {
                val env = JSONObject(String(payload, Charsets.UTF_8))
                when (env.optString("type")) {
                    "hello" -> {
                        val start = streamStart
                        if (streaming && start != null) send(c, Wire.FRAME_CONTROL, start)
                    }
                    "time_probe" -> {
                        val probe = env.getJSONObject("payload")
                        val now = Clock.nowUs()
                        probe.put("t1", now)
                        probe.put("t2", now)
                        val reply = JSONObject().apply {
                            put("type", "time_probe")
                            put("payload", probe)
                        }.toString().toByteArray(Charsets.UTF_8)
                        send(c, Wire.FRAME_CONTROL, reply)
                    }
                    "sink_report" -> {
                        env.optJSONObject("payload")?.let { applySinkReport(it) }
                    }
                }
            } catch (e: Exception) {
                Log.w(TAG, "control error: $e")
            }
        }
        closeClient(c)
        clients.remove(c)
        Log.i(TAG, "sink disconnected")
    }

    private fun send(c: Client, kind: Int, payload: ByteArray) {
        synchronized(c.lock) {
            if (c.closed) return
            try {
                Wire.writeFrame(c.out, kind, payload)
            } catch (e: Exception) {
                closeClient(c)
            }
        }
    }

    private fun closeClient(c: Client) {
        c.closed = true
        try {
            c.socket.close()
        } catch (_: Exception) {
        }
    }

    fun startStream() {
        generation += 1
        seq = 0
        anchored = false
        streaming = true
        rebuildStreamStart()
        val start = streamStart ?: return
        for (c in clients) send(c, Wire.FRAME_CONTROL, start)
        Log.i(TAG, "stream_start gen=$generation lead=${leadMs}ms drop=${dropMs}ms mode=$mode")
    }

    /** Builds the current format/timing announcement without changing gen. */
    private fun rebuildStreamStart() {
        streamStart = JSONObject().apply {
            put("type", "stream_start")
            put(
                "payload", JSONObject().apply {
                    put("codec", "pcm_s16le")
                    put("sample_rate", 48_000)
                    put("channels", 2)
                    put("lead_ms", leadMs)
                    put("drop_ms", dropMs)
                    put("generation", generation)
                }
            )
        }.toString().toByteArray(Charsets.UTF_8)
    }

    /**
     * Re-announces the same generation with updated timing. Changing only the
     * lead/drop window (not gen) lets followers adjust without flushing their
     * queues or restarting the decoder.
     */
    private fun rebroadcastStart() {
        if (!streaming) return
        rebuildStreamStart()
        val start = streamStart ?: return
        for (c in clients) send(c, Wire.FRAME_CONTROL, start)
        Log.i(TAG, "stream_start updated lead=${leadMs}ms drop=${dropMs}ms")
    }

    /**
     * Adapts the shared room timing from follower feedback. A fresh drop is
     * audible, so it widens both lead and tolerance immediately; a long clean
     * stretch walks the lead back toward the 30ms floor.
     */
    private fun applySinkReport(p: JSONObject) {
        val id = p.optString("device_id")
        if (id.isEmpty()) return
        val drops = p.optLong("drops")
        val lagMs = p.optLong("lag_ms")
        val now = System.currentTimeMillis()
        var changed = false
        synchronized(adaptLock) {
            // Forget devices that stopped reporting; a stale high lag would
            // otherwise pin the room at a large lead forever.
            val stale = lastSeen.filter { now - it.value > 15_000L }.map { it.key }
            for (k in stale) {
                lastSeen.remove(k)
                lastDrops.remove(k)
            }
            val prev = lastDrops[id]
            lastDrops[id] = drops
            lastSeen[id] = now
            val grew = prev != null && drops > prev

            when {
                grew -> {
                    stableSinceMs = 0L
                    if (leadMs < 250) {
                        leadMs = minOf(250, leadMs + 20)
                        changed = true
                    }
                    if (dropMs < 400) {
                        dropMs = minOf(400, dropMs + 40)
                        changed = true
                    }
                }
                lagMs > 20 -> stableSinceMs = 0L
                stableSinceMs == 0L -> stableSinceMs = now
                now - stableSinceMs > 10_000L && leadMs > 30 -> {
                    leadMs = maxOf(30, leadMs - 10)
                    stableSinceMs = now
                    changed = true
                }
            }
        }
        if (changed) rebroadcastStart()
    }

    /** Switches the whole room between low latency and jitter-proof playback. */
    fun setMode(newMode: String) {
        val m = if (newMode == "quality") "quality" else "sync"
        synchronized(adaptLock) {
            mode = m
            if (m == "quality") {
                leadMs = 120
                dropMs = 250
            } else {
                leadMs = 30
                dropMs = 60
            }
            lastDrops.clear()
            lastSeen.clear()
            stableSinceMs = 0L
        }
        if (streaming) rebroadcastStart()
        Log.i(TAG, "mode=$m lead=${leadMs}ms drop=${dropMs}ms")
    }

    val currentMode: String get() = synchronized(adaptLock) { mode }

    fun stopStream() {
        if (!streaming) return
        streaming = false
        val stop = JSONObject().apply {
            put("type", "stream_stop")
            put("payload", JSONObject().put("generation", generation))
        }.toString().toByteArray(Charsets.UTF_8)
        for (c in clients) send(c, Wire.FRAME_CONTROL, stop)
        Log.i(TAG, "stream_stop gen=$generation")
    }

    /** Publishes one 20ms stereo frame to every connected sink. */
    fun publish(pcm: ByteArray, frames: Int) {
        if (!streaming) return
        if (!anchored) {
            // The record buffer means this frame was heard by the room roughly
            // CaptureLagUs ago; stamping the emission moment keeps followers
            // from inheriting that delay.
            baseTsUs = Clock.nowUs() - 20_000 - CaptureLagUs
            anchored = true
        }
        seq += 1
        if (clients.isEmpty()) return
        val ts = baseTsUs + seq * 20_000
        val payload = Wire.audioPayload(seq, ts, generation, frames, pcm)
        for (c in clients) send(c, Wire.FRAME_AUDIO, payload)
    }

    companion object {
        private const val TAG = "CoResoundHost"
        // Age of a captured frame when we read it (record buffer + mixer).
        private const val CaptureLagUs = 30_000L
    }
}
