package com.coresound.source

import android.Manifest
import android.app.Activity
import android.content.Intent
import android.content.pm.PackageManager
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.Gravity
import android.widget.Button
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView

class MainActivity : Activity() {
    private lateinit var status: TextView
    private lateinit var primary: Button
    private lateinit var modeButton: Button
    private val handler = Handler(Looper.getMainLooper())

    private val permissionRequest = 1001
    private val projectionRequest = 1002
    private var pendingClaim = false

    private val ticker = object : Runnable {
        override fun run() {
            status.text = RoomService.State.text
            primary.text = if (RoomService.State.claimed) {
                "停止用本机声音"
            } else {
                "用本机声音当同步源"
            }
            modeButton.text = if (RoomService.Mode == "quality") {
                "模式：音质优先（点切换）"
            } else {
                "模式：同步优先（点切换）"
            }
            handler.postDelayed(this, 300)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)

        // Dev hook: when the LAN isolates clients, the link is tunnelled and
        // the follower needs a fixed address instead of the discovered one.
        intent?.getStringExtra("bridge")?.let { RoomService.Bridge = it }

        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(48, 96, 48, 48)
            gravity = Gravity.START
        }

        val title = TextView(this).apply {
            text = "音源共响"
            textSize = 26f
        }
        val authorView = TextView(this).apply {
            text = "作者：楚明昊"
            textSize = 13f
            setPadding(0, 6, 0, 2)
        }
        val siteView = TextView(this).apply {
            text = "官网：https://serve.kesug.com"
            textSize = 13f
            setTextColor(0xFF2196F3.toInt())
            paintFlags = paintFlags or android.graphics.Paint.UNDERLINE_TEXT_FLAG
            setPadding(0, 0, 0, 12)
            setOnClickListener {
                try {
                    startActivity(
                        Intent(Intent.ACTION_VIEW, android.net.Uri.parse("https://serve.kesug.com"))
                    )
                } catch (_: Exception) {
                    // No browser installed; the address is still visible above.
                }
            }
        }
        val hintView = TextView(this).apply {
            text = "打开就在房间里了，不用点“加入”，也不用填 IP。\n" +
                "任何一台设备放声音，其他设备都会自动跟着放。"
            textSize = 13f
            setPadding(0, 12, 0, 20)
        }

        status = TextView(this).apply {
            text = RoomService.State.text
            textSize = 16f
            setPadding(0, 8, 0, 24)
        }

        primary = Button(this).apply {
            text = "用本机声音当同步源"
            setOnClickListener {
                if (RoomService.State.claimed) {
                    startService(Intent(this@MainActivity, RoomService::class.java).apply {
                        action = RoomService.ACTION_RELEASE
                    })
                } else {
                    ensurePermissions(claim = true)
                }
            }
        }
        modeButton = Button(this).apply {
            text = "模式：同步优先（点切换）"
            setOnClickListener {
                // The source decides for the whole room and ships the new
                // timing in stream_start; other devices need no interaction.
                val next = if (RoomService.Mode == "quality") "sync" else "quality"
                startService(Intent(this@MainActivity, RoomService::class.java).apply {
                    action = RoomService.ACTION_MODE
                    putExtra(RoomService.EXTRA_MODE, next)
                })
            }
        }
        val toneButton = Button(this).apply {
            text = "播放 10 秒测试音"
            setOnClickListener { playTestTone() }
        }
        val stopButton = Button(this).apply {
            text = "退出房间"
            setOnClickListener {
                startService(Intent(this@MainActivity, RoomService::class.java).apply {
                    action = RoomService.ACTION_STOP
                })
            }
        }

        root.addView(title)
        root.addView(authorView)
        root.addView(siteView)
        root.addView(hintView)
        root.addView(ScrollView(this).apply { addView(status) })
        root.addView(primary)
        root.addView(modeButton)
        root.addView(toneButton)
        root.addView(stopButton)
        setContentView(root)

        // Opening the app is enough to join.
        ensurePermissions(claim = false)
    }

    override fun onResume() {
        super.onResume()
        handler.post(ticker)
    }

    override fun onPause() {
        super.onPause()
        handler.removeCallbacks(ticker)
    }

    private fun ensurePermissions(claim: Boolean) {
        val missing = mutableListOf<String>()
        if (claim && checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
            missing.add(Manifest.permission.RECORD_AUDIO)
        }
        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            missing.add(Manifest.permission.POST_NOTIFICATIONS)
        }
        if (missing.isNotEmpty()) {
            pendingClaim = claim
            requestPermissions(missing.toTypedArray(), permissionRequest)
            return
        }
        if (claim) requestProjection() else joinRoom()
    }

    override fun onRequestPermissionsResult(
        requestCode: Int,
        permissions: Array<out String>,
        grantResults: IntArray
    ) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode != permissionRequest) return
        if (grantResults.isNotEmpty() && grantResults.all { it == PackageManager.PERMISSION_GRANTED }) {
            if (pendingClaim) requestProjection() else joinRoom()
        } else {
            RoomService.State.text = "权限被拒绝。只当接收端也需要通知权限。"
        }
    }

    private fun joinRoom() {
        startForegroundService(Intent(this, RoomService::class.java).apply {
            action = RoomService.ACTION_JOIN
        })
    }

    private fun requestProjection() {
        joinRoom()
        val manager = getSystemService(MEDIA_PROJECTION_SERVICE) as MediaProjectionManager
        startActivityForResult(manager.createScreenCaptureIntent(), projectionRequest)
    }

    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode != projectionRequest) return
        if (resultCode != RESULT_OK || data == null) {
            RoomService.State.text = "没有授权抓取本机声音，暂时只能当接收端。"
            return
        }
        startForegroundService(Intent(this, RoomService::class.java).apply {
            action = RoomService.ACTION_CLAIM
            putExtra(RoomService.EXTRA_RESULT_CODE, resultCode)
            putExtra(RoomService.EXTRA_RESULT_DATA, data)
        })
    }

    private fun playTestTone() {
        Thread {
            val sampleRate = 48_000
            val frames = 960
            val minBuffer = android.media.AudioTrack.getMinBufferSize(
                sampleRate,
                android.media.AudioFormat.CHANNEL_OUT_STEREO,
                android.media.AudioFormat.ENCODING_PCM_16BIT
            )
            val track = android.media.AudioTrack.Builder()
                .setAudioAttributes(
                    android.media.AudioAttributes.Builder()
                        .setUsage(android.media.AudioAttributes.USAGE_MEDIA)
                        .setContentType(android.media.AudioAttributes.CONTENT_TYPE_MUSIC)
                        .build()
                )
                .setAudioFormat(
                    android.media.AudioFormat.Builder()
                        .setEncoding(android.media.AudioFormat.ENCODING_PCM_16BIT)
                        .setSampleRate(sampleRate)
                        .setChannelMask(android.media.AudioFormat.CHANNEL_OUT_STEREO)
                        .build()
                )
                .setBufferSizeInBytes(maxOf(minBuffer, frames * 2 * 2 * 4))
                .setTransferMode(android.media.AudioTrack.MODE_STREAM)
                .build()
            track.play()
            val buf = ShortArray(frames * 2)
            for (block in 0 until 500) {
                for (i in 0 until frames) {
                    val t = (block * frames + i).toDouble() / sampleRate
                    val v = (0.25 * 32767 * (0.6 * kotlin.math.sin(2 * Math.PI * 440 * t) +
                        0.4 * kotlin.math.sin(2 * Math.PI * 660 * t))).toInt().toShort()
                    buf[i * 2] = v
                    buf[i * 2 + 1] = v
                }
                track.write(buf, 0, buf.size)
            }
            track.stop()
            track.release()
        }.start()
    }
}
