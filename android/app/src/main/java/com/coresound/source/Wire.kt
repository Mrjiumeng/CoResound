package com.coresound.source

import java.io.InputStream
import java.io.OutputStream

/**
 * Wire format is identical to coresound/core/transport.go:
 *   frame  = u32be(length) + u8(kind) + payload
 *   control payload = JSON envelope {type, payload}
 *   audio payload   = u32be(header_len) + JSON header + raw s16le PCM
 */
object Wire {
    const val FRAME_CONTROL = 1
    const val FRAME_AUDIO = 2
    private const val MAX_FRAME = 8 shl 20

    fun writeFrame(out: OutputStream, kind: Int, payload: ByteArray) {
        if (payload.size > MAX_FRAME) return
        val hdr = ByteArray(5)
        hdr[0] = (payload.size ushr 24).toByte()
        hdr[1] = (payload.size ushr 16).toByte()
        hdr[2] = (payload.size ushr 8).toByte()
        hdr[3] = payload.size.toByte()
        hdr[4] = kind.toByte()
        out.write(hdr)
        out.write(payload)
        out.flush()
    }

    /** Packs an audio frame header plus PCM body. */
    fun audioPayload(seq: Long, tsUs: Long, generation: Long, frames: Int, pcm: ByteArray): ByteArray {
        val header = org.json.JSONObject().apply {
            put("seq", seq)
            put("source_ts_us", tsUs)
            put("generation", generation)
            put("frames", frames)
            put("bytes", pcm.size)
        }.toString().toByteArray(Charsets.UTF_8)

        val out = ByteArray(4 + header.size + pcm.size)
        putInt(out, 0, header.size)
        System.arraycopy(header, 0, out, 4, header.size)
        System.arraycopy(pcm, 0, out, 4 + header.size, pcm.size)
        return out
    }

    fun putInt(buf: ByteArray, offset: Int, value: Int) {
        buf[offset] = (value ushr 24).toByte()
        buf[offset + 1] = (value ushr 16).toByte()
        buf[offset + 2] = (value ushr 8).toByte()
        buf[offset + 3] = value.toByte()
    }

    fun getInt(buf: ByteArray, offset: Int): Int {
        return ((buf[offset].toInt() and 0xff) shl 24) or
            ((buf[offset + 1].toInt() and 0xff) shl 16) or
            ((buf[offset + 2].toInt() and 0xff) shl 8) or
            (buf[offset + 3].toInt() and 0xff)
    }
}

/** Blocking frame reader; returns null at end of stream. */
class FrameReader(private val input: InputStream) {
    private val header = ByteArray(5)

    fun next(): Pair<Int, ByteArray>? {
        if (!readFully(header)) return null
        val n = ((header[0].toInt() and 0xff) shl 24) or
            ((header[1].toInt() and 0xff) shl 16) or
            ((header[2].toInt() and 0xff) shl 8) or
            (header[3].toInt() and 0xff)
        if (n < 0 || n > (8 shl 20)) return null
        val payload = ByteArray(n)
        if (n > 0 && !readFully(payload)) return null
        return header[4].toInt() to payload
    }

    private fun readFully(buf: ByteArray): Boolean {
        var off = 0
        while (off < buf.size) {
            val got = input.read(buf, off, buf.size - off)
            if (got <= 0) return false
            off += got
        }
        return true
    }
}

/** Splits an audio payload into its JSON header and PCM body. */
class AudioChunk(val seq: Long, val sourceTsUs: Long, val generation: Long, val frames: Int, val body: ByteArray) {
    companion object {
        fun parse(payload: ByteArray): AudioChunk? {
            if (payload.size < 4) return null
            val hn = Wire.getInt(payload, 0)
            if (hn <= 0 || 4 + hn > payload.size) return null
            return try {
                val json = org.json.JSONObject(String(payload, 4, hn, Charsets.UTF_8))
                AudioChunk(
                    json.optLong("seq"),
                    json.optLong("source_ts_us"),
                    json.optLong("generation"),
                    json.optInt("frames"),
                    payload.copyOfRange(4 + hn, payload.size)
                )
            } catch (e: Exception) {
                null
            }
        }
    }
}

/** Microsecond monotonic clock, same domain as SystemClock.elapsedRealtimeNanos. */
object Clock {
    fun nowUs(): Long = System.nanoTime() / 1000
}
