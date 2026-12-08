package com.coresound.source

import android.content.Context
import android.net.wifi.WifiManager
import android.util.Log
import org.json.JSONObject
import java.net.DatagramPacket
import java.net.DatagramSocket
import java.net.InetAddress
import java.net.InetSocketAddress

/** One device seen on the LAN. */
data class Peer(
    val id: String,
    val name: String,
    val addr: String,
    val port: Int,
    val playing: Boolean,
    val gen: Long,
    val lastSeen: Long,
)

/**
 * Zero-config LAN discovery. Every device beacons a small JSON datagram over
 * UDP broadcast; nobody ever types an IP address. Mirrors core/discovery.go.
 */
class Discovery(
    private val id: String,
    private val name: String,
    private val tcpPort: Int,
    private val onChange: (List<Peer>) -> Unit,
) {
    @Volatile private var playing = false
    @Volatile private var gen = 0L

    private var socket: DatagramSocket? = null
    private var multicastLock: WifiManager.MulticastLock? = null
    private var rxThread: Thread? = null
    private var txThread: Thread? = null
    @Volatile private var running = false

    private val table = HashMap<String, Peer>()
    private val replied = HashMap<String, Long>()
    @Volatile private var localIP = ""

    fun start(context: Context) {
        if (running) return
        running = true

        // Wi-Fi drops broadcast frames unless a multicast lock is held.
        try {
            val wifi = context.applicationContext.getSystemService(Context.WIFI_SERVICE) as WifiManager
            multicastLock = wifi.createMulticastLock("coresound-discovery").apply {
                setReferenceCounted(false)
                acquire()
            }
        } catch (e: Exception) {
            Log.w(TAG, "multicast lock unavailable: $e")
        }

        socket = DatagramSocket(null).apply {
            reuseAddress = true
            broadcast = true
            bind(InetSocketAddress(DiscoveryPort))
        }

        localIP = detectLocalIP()
        rxThread = Thread { rxLoop() }.also { it.start() }
        txThread = Thread { txLoop() }.also { it.start() }
        Log.i(TAG, "discovery up on udp/$DiscoveryPort port=$tcpPort ip=$localIP")
    }

    /** The LAN address this device advertises, so peers never guess it. */
    private fun detectLocalIP(): String {
        try {
            for (nif in java.net.NetworkInterface.getNetworkInterfaces()) {
                if (!nif.isUp || nif.isLoopback) continue
                for (addr in nif.inetAddresses) {
                    val ip = addr as? java.net.Inet4Address ?: continue
                    if (ip.isLoopbackAddress || ip.isLinkLocalAddress) continue
                    return ip.hostAddress ?: continue
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "detectLocalIP failed: $e")
        }
        return ""
    }

    fun stop() {
        running = false
        try {
            socket?.close()
        } catch (_: Exception) {
        }
        socket = null
        multicastLock?.release()
        multicastLock = null
        rxThread?.interrupt()
        txThread?.interrupt()
    }

    fun setPlaying(value: Boolean, generation: Long) {
        playing = value
        gen = generation
        announce()
    }

    fun nextGen(): Long {
        var max = gen
        synchronized(table) {
            for (p in table.values) if (p.gen > max) max = p.gen
        }
        return max + 1
    }

    fun peers(): List<Peer> {
        val cutoff = System.currentTimeMillis() - PeerTtlMs
        synchronized(table) {
            table.entries.removeAll { it.value.lastSeen < cutoff }
            return table.values.sortedWith(
                compareByDescending<Peer> { it.playing }
                    .thenByDescending { it.gen }
                    .thenBy { it.id }
            )
        }
    }

    private fun txLoop() {
        while (running) {
            announce()
            try {
                Thread.sleep(AnnounceEveryMs)
            } catch (_: InterruptedException) {
                return
            }
        }
    }

    private fun announce() {
        val s = socket ?: return
        val body = JSONObject().apply {
            put("m", Magic)
            put("id", id)
            put("name", name)
            put("tcp_port", tcpPort)
            put("ip", localIP)
            put("playing", playing)
            put("gen", gen)
            put("kind", "room")
        }.toString().toByteArray(Charsets.UTF_8)
        for (target in broadcastTargets()) {
            try {
                s.send(DatagramPacket(body, body.size, target, DiscoveryPort))
            } catch (e: Exception) {
                Log.w(TAG, "announce to $target failed: $e")
            }
        }
    }

    private fun broadcastTargets(): List<InetAddress> {
        val out = ArrayList<InetAddress>(2)
        try {
            out.add(InetAddress.getByName("255.255.255.255"))
        } catch (_: Exception) {
        }
        return out
    }

    private fun rxLoop() {
        val s = socket ?: return
        val buf = ByteArray(2048)
        while (running) {
            try {
                val packet = DatagramPacket(buf, buf.size)
                s.receive(packet)
                val text = String(packet.data, 0, packet.length, Charsets.UTF_8)
                val json = JSONObject(text)
                if (json.optString("m") != Magic) continue
                val peerId = json.optString("id")
                if (peerId.isEmpty() || peerId == id) continue
                // Prefer the address the peer advertises for itself, so a
                // multi-homed sender never flips between interfaces.
                val advertised = json.optString("ip")
                val host = if (advertised.isNotEmpty()) advertised else packet.address.hostAddress ?: continue
                val peer = Peer(
                    id = peerId,
                    name = json.optString("name", peerId),
                    addr = host,
                    port = json.optInt("tcp_port", 8900),
                    playing = json.optBoolean("playing"),
                    gen = json.optLong("gen"),
                    lastSeen = System.currentTimeMillis(),
                )
                val changed = synchronized(table) {
                    val prev = table[peer.id]
                    table[peer.id] = peer
                    prev == null || prev.playing != peer.playing || prev.gen != peer.gen ||
                        prev.port != peer.port || prev.addr != peer.addr
                }
                if (changed) {
                    Log.i(TAG, "peer ${peer.name} ${peer.addr}:${peer.port} playing=${peer.playing} gen=${peer.gen}")
                    onChange(peers())
                }
                replyUnicast(packet.address.hostAddress ?: continue)
            } catch (e: Exception) {
                if (!running) return
                Log.w(TAG, "rx error: $e")
            }
        }
    }

    /**
     * Answers a beacon directly. Wi-Fi drivers and AP isolation often drop
     * broadcast in one direction only, so a unicast echo keeps discovery
     * working no matter which way broadcasts happen to get through.
     */
    private fun replyUnicast(host: String) {
        if (host.isEmpty()) return
        val now = System.currentTimeMillis()
        synchronized(replied) {
            val last = replied[host]
            if (last != null && now - last < 2_000) return
            replied[host] = now
        }
        val s = socket ?: return
        val body = JSONObject().apply {
            put("m", Magic)
            put("id", id)
            put("name", name)
            put("tcp_port", tcpPort)
            put("ip", localIP)
            put("playing", playing)
            put("gen", gen)
            put("kind", "room")
        }.toString().toByteArray(Charsets.UTF_8)
        try {
            s.send(DatagramPacket(body, body.size, InetAddress.getByName(host), DiscoveryPort))
        } catch (e: Exception) {
            Log.w(TAG, "unicast reply to $host failed: $e")
        }
    }

    companion object {
        private const val TAG = "CoResoundDisc"
        const val DiscoveryPort = 8901
        private const val Magic = "coresound/1"
        private const val AnnounceEveryMs = 1200L
        private const val PeerTtlMs = 6000L
    }
}
