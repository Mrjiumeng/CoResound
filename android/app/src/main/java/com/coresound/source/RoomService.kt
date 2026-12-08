package com.coresound.source

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.media.AudioAttributes
import android.media.AudioFormat
import android.media.AudioPlaybackCaptureConfiguration
import android.media.AudioRecord
import android.media.projection.MediaProjection
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import android.provider.Settings
import android.util.Log
import kotlin.math.sqrt

/**
 * One symmetrical room peer. It joins the LAN, follows whichever device is
 * currently producing sound, and can hand the source role to itself the moment
 * this phone starts playing something. No IP entry, no fixed server.
 */
class RoomService : Service() {
    private var discovery: Discovery? = null
    private var localHost: LocalHost? = null
    private var follower: Follower? = null
    private var followerKey = ""
    private var followerName: String? = null
    @Volatile private var note: String = ""

    private var reconcileThread: Thread? = null
    @Volatile private var joinLoop = false

    private var record: AudioRecord? = null
    private var captureThread: Thread? = null
    private var projection: MediaProjection? = null
    @Volatile private var capturing = false
    @Volatile private var claimed = false

    private val deviceName: String by lazy { Build.MODEL }
    private val deviceId: String by lazy {
        val androidId = Settings.Secure.getString(contentResolver, Settings.Secure.ANDROID_ID) ?: ""
        "android-" + (androidId.takeLast(8).ifEmpty { Build.MODEL.lowercase() })
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_JOIN -> join()
            ACTION_CLAIM -> claimWithProjection(intent)
            ACTION_RELEASE -> release()
            ACTION_MODE -> setMode(intent)
            ACTION_STOP -> shutdown()
        }
        return START_NOT_STICKY
    }

    private fun join() {
        if (joinLoop) return
        startForegroundCompat(ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PLAYBACK)

        val host = LocalHost(deviceId, deviceName, PreferedPort)
        host.setMode(Mode)
        host.start()
        localHost = host

        val disc = Discovery(deviceId, deviceName, host.port) { peers ->
            publishState(peers)
        }
        disc.start(this)
        discovery = disc

        joinLoop = true
        State.joined = true
        reconcileThread = Thread { reconcileLoop() }.also { it.start() }
        Thread { statusLoop() }.start()
        Log.i(TAG, "joined room as $deviceId (${host.port})")
        note = "已加入房间。在哪台设备上放声音，大家就跟着一起放。"
        render()
    }

    private fun reconcileLoop() {
        while (joinLoop) {
            try {
                reconcile()
            } catch (e: Exception) {
                Log.w(TAG, "reconcile error: $e")
            }
            try {
                Thread.sleep(300)
            } catch (_: InterruptedException) {
                return
            }
        }
    }

    private fun reconcile() {
        val disc = discovery ?: return
        val peers = disc.peers()
        val selfGen = currentGen()
        val best = peers.firstOrNull { outranksSelf(it, selfGen) }
        if (best != null) {
            follow(best)
        } else {
            stopFollowing()
        }
    }

    /** Does this peer deserve to own the stream instead of us? */
    private fun outranksSelf(p: Peer, selfGen: Long): Boolean {
        if (!p.playing) return false // idle peers never outrank us
        if (!claimed) return true // they are playing, we are not
        if (p.gen != selfGen) return p.gen > selfGen
        return p.id > deviceId
    }

    private fun currentGen(): Long = localHost?.generation ?: 0L

    private fun follow(p: Peer) {
        val override = Bridge
        val addr = override?.substringBeforeLast(':') ?: p.addr
        val port = override?.substringAfterLast(':')?.toIntOrNull() ?: p.port
        val key = "$addr:$port"
        if (follower != null && followerKey == key) return
        stopFollowing()
        followerKey = key
        val f = Follower(addr, port, deviceId, deviceName) { msg ->
            // Internal diagnostics stay in logcat; the screen shows state only.
            Log.i(TAG, msg)
        }
        follower = f
        followerName = p.name
        Log.i(TAG, "following ${p.name} at $addr:$port")
        Thread {
            try {
                f.run()
            } catch (e: Exception) {
                if (!f.stopped) Log.w(TAG, "follower stopped: $e")
            } finally {
                if (follower === f) {
                    follower = null
                    followerKey = ""
                }
            }
        }.start()
        updateNotification("正在跟随 ${p.name}")
    }

    private fun stopFollowing() {
        val f = follower ?: return
        follower = null
        followerKey = ""
        followerName = null
        f.stop()
    }

    private fun claimWithProjection(intent: Intent) {
        val resultCode = intent.getIntExtra(EXTRA_RESULT_CODE, 0)
        val data: Intent? = if (Build.VERSION.SDK_INT >= 33) {
            intent.getParcelableExtra(EXTRA_RESULT_DATA, Intent::class.java)
        } else {
            @Suppress("DEPRECATION")
            intent.getParcelableExtra(EXTRA_RESULT_DATA)
        }
        if (data == null) {
            publishStatus("没有拿到系统声音授权")
            return
        }
        startForegroundCompat(
            ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PLAYBACK or
                ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION
        )

        val manager = getSystemService(MEDIA_PROJECTION_SERVICE) as MediaProjectionManager
        projection = manager.getMediaProjection(resultCode, data)
        projection?.registerCallback(object : MediaProjection.Callback() {
            override fun onStop() {
                stopCapture()
            }
        }, Handler(Looper.getMainLooper()))

        startCapture()
        publishStatus("已开启本机声音抓取：播放声音时会自动接管房间")
        updateNotification("监听本机声音")
    }

    private fun startCapture() {
        val p = projection ?: return
        if (capturing) return
        val config = AudioPlaybackCaptureConfiguration.Builder(p)
            .addMatchingUsage(AudioAttributes.USAGE_MEDIA)
            .addMatchingUsage(AudioAttributes.USAGE_GAME)
            .addMatchingUsage(AudioAttributes.USAGE_UNKNOWN)
            .build()
        val fmt = AudioFormat.Builder()
            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
            .setSampleRate(SampleRate)
            .setChannelMask(AudioFormat.CHANNEL_IN_STEREO)
            .build()
        val minBuffer = AudioRecord.getMinBufferSize(
            SampleRate, AudioFormat.CHANNEL_IN_STEREO, AudioFormat.ENCODING_PCM_16BIT
        )
        val rec = AudioRecord.Builder()
            .setAudioFormat(fmt)
            // A deep record buffer means every frame we read is already old, and
            // that age lands directly on the follower's lag. Keep it at two
            // frames, which is the smallest the platform allows.
            .setBufferSizeInBytes(maxOf(minBuffer, FrameSamples * Channels * 2 * 2))
            .setAudioPlaybackCaptureConfig(config)
            .build()
        if (rec.state != AudioRecord.STATE_INITIALIZED) {
            rec.release()
            publishStatus("系统拒绝了声音抓取")
            return
        }
        record = rec
        capturing = true
        rec.startRecording()
        captureThread = Thread { captureLoop(rec) }.also { it.start() }
        Log.i(TAG, "capture started buffer=${rec.bufferSizeInFrames}")
    }

    private fun captureLoop(rec: AudioRecord) {
        val samples = ShortArray(FrameSamples * Channels)
        val bytes = ByteArray(FrameSamples * Channels * 2)
        var loud = 0
        var quiet = 0
        while (capturing) {
            val n = rec.read(samples, 0, samples.size)
            if (n <= 0) continue

            var sum = 0.0
            for (i in 0 until n) {
                val v = samples[i].toInt()
                sum += (v * v).toDouble()
            }
            val rms = sqrt(sum / (n.coerceAtLeast(1) * 32768.0 * 32768.0))

            if (!claimed) {
                // While relaying another device we are also playing its audio
                // out loud; claiming then would capture our own echo and start
                // a claim ping-pong between the two devices.
                if (follower != null) {
                    loud = 0
                    continue
                }
                if (rms > ClaimRms) loud++ else loud = 0
                if (loud >= ClaimHold) {
                    loud = 0
                    quiet = 0
                    claim()
                }
                continue
            }

            if (rms < QuietRms) quiet++ else quiet = 0
            if (quiet >= QuietHold) {
                quiet = 0
                release()
                continue
            }

            for (i in 0 until n) {
                val v = samples[i].toInt()
                bytes[i * 2] = (v and 0xff).toByte()
                bytes[i * 2 + 1] = ((v shr 8) and 0xff).toByte()
            }
            localHost?.publish(bytes.copyOf(n * 2), n / Channels)
        }
    }

    private fun claim() {
        val disc = discovery ?: return
        val host = localHost ?: return
        if (claimed) return
        stopFollowing()
        val gen = disc.nextGen()
        host.startStream()
        disc.setPlaying(true, gen)
        claimed = true
        Log.i(TAG, "claimed as source gen=$gen")
        publishStatus("本机正在播放 → 已接管房间")
        updateNotification("正在广播本机声音")
    }

    private fun release() {
        val disc = discovery ?: return
        val host = localHost ?: return
        if (!claimed) return
        claimed = false
        val gen = disc.nextGen()
        host.stopStream()
        disc.setPlaying(false, gen)
        Log.i(TAG, "released source")
        publishStatus("本机停止播放 → 已让出房间")
        updateNotification("已加入 · 等待同步")
    }

    /**
     * The source decides the timing for the whole room, so switching mode here
     * is pushed to every follower through stream_start. Followers need no UI.
     */
    private fun setMode(intent: Intent) {
        val m = intent.getStringExtra(EXTRA_MODE) ?: return
        Mode = if (m == "quality") "quality" else "sync"
        localHost?.setMode(Mode)
        publishStatus(
            if (Mode == "quality") "已切换：音质优先（缓冲更大，网络抖动也不卡）"
            else "已切换：同步优先（延迟最低，约 30ms）"
        )
    }

    private fun stopCapture() {
        capturing = false
        try {
            record?.stop()
        } catch (_: Exception) {
        }
        record?.release()
        record = null
        projection?.stop()
        projection = null
        captureThread?.interrupt()
        captureThread = null
        if (claimed) {
            claimed = false
            localHost?.stopStream()
            discovery?.setPlaying(false, discovery?.nextGen() ?: 1)
        }
        updateNotification("已加入 · 等待同步")
    }

    private fun shutdown() {
        joinLoop = false
        reconcileThread?.interrupt()
        reconcileThread = null
        stopFollowing()
        stopCapture()
        discovery?.stop()
        discovery = null
        localHost?.stop()
        localHost = null
        claimed = false
        State.joined = false
        State.claimed = false
        State.text = "已退出房间"
        stopForeground(STOP_FOREGROUND_REMOVE)
        stopSelf()
    }

    /** Refreshes the UI/notification text a few times a second. */
    private fun statusLoop() {
        while (joinLoop) {
            try {
                render()
            } catch (e: Exception) {
                Log.w(TAG, "render failed: $e")
            }
            try {
                Thread.sleep(300)
            } catch (_: InterruptedException) {
                return
            }
        }
    }

    private fun render() {
        val sb = StringBuilder()
        val f = follower
        when {
            claimed -> sb.append("本机正在播放 → 已同步给 ${localHost?.clientCount ?: 0} 台设备")
            f != null -> sb.append("正在跟随「${followerName ?: "其他设备"}」的声音")
            else -> sb.append("房间空闲：在哪台设备上放声音，大家都会跟着放")
        }
        sb.append("\n\n")

        val peers = discovery?.peers() ?: emptyList()
        if (peers.isEmpty()) {
            sb.append("附近还没有其他设备\n")
        } else {
            for (p in peers) {
                sb.append(if (p.playing) "● " else "○ ").append(p.name)
                sb.append(if (p.playing) " 正在播放" else " 空闲")
                sb.append("\n")
            }
        }
        sb.append("\n模式：").append(if (Mode == "quality") "音质优先" else "同步优先")
        if (claimed) {
            // Show the values the adaptive loop actually settled on, so the
            // user can see latency tighten or widen as the network changes.
            sb.append(" · lead ${localHost?.leadMs ?: 30}ms / drop ${localHost?.dropMs ?: 60}ms")
        }
        if (f != null) {
            sb.append("\n已播放 ${f.played} 块 · 缓冲 ${f.queueDepth} 块 · 丢弃 ${f.dropped}")
        }
        if (note.isNotEmpty()) {
            sb.append("\n\n").append(note)
        }
        State.text = sb.toString()
        State.claimed = claimed
    }

    private fun publishState(peers: List<Peer>) {
        render()
    }

    private fun publishStatus(msg: String) {
        note = msg
        render()
    }

    private fun updateNotification(text: String) {
        val manager = getSystemService(NOTIFICATION_SERVICE) as NotificationManager
        manager.notify(NotificationId, buildNotification(text))
    }

    private fun startForegroundCompat(type: Int) {
        val notification = buildNotification("正在加入房间")
        if (Build.VERSION.SDK_INT >= 29) {
            startForeground(NotificationId, notification, type)
        } else {
            startForeground(NotificationId, notification)
        }
    }

    private fun buildNotification(text: String): Notification {
        val manager = getSystemService(NOTIFICATION_SERVICE) as NotificationManager
        if (Build.VERSION.SDK_INT >= 26) {
            manager.createNotificationChannel(
                NotificationChannel(ChannelId, "音源共响", NotificationManager.IMPORTANCE_LOW)
            )
        }
        val open = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE
        )
        return Notification.Builder(this, ChannelId)
            .setContentTitle("音源共响")
            .setContentText(text)
            .setSmallIcon(android.R.drawable.ic_media_play)
            .setOngoing(true)
            .setContentIntent(open)
            .build()
    }

    companion object {
        private const val TAG = "CoResoundRoom"
        private const val ChannelId = "coresound_room"
        private const val NotificationId = 7
        private const val PreferedPort = 8910
        private const val SampleRate = 48_000
        private const val Channels = 2
        private const val FrameSamples = 960

        private const val ClaimRms = 0.004
        private const val QuietRms = 0.0015
        private const val ClaimHold = 6
        private const val QuietHold = 150

        const val ACTION_JOIN = "com.coresound.source.JOIN"
        const val ACTION_CLAIM = "com.coresound.source.CLAIM"
        const val ACTION_RELEASE = "com.coresound.source.RELEASE"
        const val ACTION_MODE = "com.coresound.source.MODE"
        const val ACTION_STOP = "com.coresound.source.STOP"
        const val EXTRA_RESULT_CODE = "result_code"
        const val EXTRA_RESULT_DATA = "result_data"
        const val EXTRA_MODE = "mode"

        /** Source-side room profile: "sync" (30ms) or "quality" (120ms). */
        @Volatile var Mode: String = "sync"

        /**
         * Optional host:port used instead of the discovered address when the
         * LAN blocks direct device traffic (AP isolation). Set through the
         * activity intent, e.g. --es bridge 127.0.0.1:8900 over adb reverse.
         */
        @Volatile var Bridge: String? = null
    }

    /** UI reads this; kept tiny so polling from the activity is cheap. */
    object State {
        @Volatile var text: String = "正在启动…"
        @Volatile var claimed: Boolean = false
        @Volatile var joined: Boolean = false
    }
}
