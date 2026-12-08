// Copyright (c) 2026 CoResound contributors.
// Zero-config LAN discovery: every device beacons over UDP broadcast so no
// address ever has to be typed in by hand.

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"sync"
	"syscall"
	"time"
)

const (
	// DiscoveryPort is the UDP port every room instance listens on.
	DiscoveryPort  = 8901
	discoveryMagic = "coresound/1"

	announceEvery = 1200 * time.Millisecond
	peerTTL       = 6 * time.Second
)

// Announce is the UDP beacon each device broadcasts continuously.
type Announce struct {
	Magic   string `json:"m"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	TCPPort int    `json:"tcp_port"`
	// IP is this device's own LAN address. Carrying it inside the payload keeps
	// the peer address stable: a multi-homed host broadcasts on several
	// interfaces, and trusting the packet source would flip the address between
	// them, leaving followers dialling an unreachable one.
	IP      string `json:"ip,omitempty"`
	Playing bool   `json:"playing"`
	Gen     uint64 `json:"gen"`
	Kind    string `json:"kind,omitempty"`
}

// Peer is one discovered device.
type Peer struct {
	Announce
	Addr     string
	LastSeen time.Time
}

// Better reports whether a outranks b as the active playback source.
// A device that is actually playing wins; then the newer claim generation;
// ties break on device id so every node computes the same answer alone.
func (a Announce) Better(b Announce) bool {
	if a.Playing != b.Playing {
		return a.Playing
	}
	if a.Gen != b.Gen {
		return a.Gen > b.Gen
	}
	return a.ID > b.ID
}

// Discovery keeps a live table of nearby devices.
type Discovery struct {
	ID      string
	Name    string
	TCPPort int
	Port    int

	mu      sync.Mutex
	peers   map[string]*Peer
	replied map[string]time.Time
	localIP string
	playing bool
	gen     uint64

	conn *net.UDPConn
	stop chan struct{}
	once sync.Once
	wg   sync.WaitGroup

	// OnPeers fires whenever the peer table changes materially.
	OnPeers func([]Peer)
}

// NewDiscovery builds a discovery service for one device.
func NewDiscovery(id, name string, tcpPort int) *Discovery {
	return &Discovery{
		ID:      id,
		Name:    name,
		TCPPort: tcpPort,
		Port:    DiscoveryPort,
		peers:   make(map[string]*Peer),
		replied: make(map[string]time.Time),
		stop:    make(chan struct{}),
	}
}

// Start opens the broadcast socket and begins beaconing.
func (d *Discovery) Start() error {
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		var sockErr error
		_ = c.Control(func(fd uintptr) {
			sockErr = setReuseAddr(fd)
			if sockErr == nil {
				sockErr = setBroadcast(fd)
			}
		})
		return sockErr
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf("0.0.0.0:%d", d.Port))
	if err != nil {
		return fmt.Errorf("discovery listen: %w", err)
	}
	conn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return fmt.Errorf("discovery: unexpected socket type %T", pc)
	}
	d.conn = conn
	d.localIP = pickLocalIP()

	d.wg.Add(2)
	go d.readLoop()
	go d.beaconLoop()
	return nil
}

// Stop shuts discovery down.
func (d *Discovery) Stop() {
	d.once.Do(func() { close(d.stop) })
	if d.conn != nil {
		_ = d.conn.Close()
	}
	d.wg.Wait()
}

// SetPlaying publishes this device's source state immediately.
func (d *Discovery) SetPlaying(playing bool, gen uint64) {
	d.mu.Lock()
	d.playing = playing
	d.gen = gen
	d.mu.Unlock()
	d.sendAnnounce()
}

// NextGen returns a claim generation that outranks every device we can see.
func (d *Discovery) NextGen() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	max := d.gen
	for _, p := range d.peers {
		if p.Gen > max {
			max = p.Gen
		}
	}
	return max + 1
}

// LocalIP is the address this device advertises to peers.
func (d *Discovery) LocalIP() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.localIP
}

// SelfAnnounce returns this device's current beacon contents.
func (d *Discovery) SelfAnnounce() Announce {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.makeAnnounceLocked()
}

func (d *Discovery) makeAnnounceLocked() Announce {
	return Announce{
		Magic: discoveryMagic, ID: d.ID, Name: d.Name,
		TCPPort: d.TCPPort, IP: d.localIP, Playing: d.playing, Gen: d.gen, Kind: "room",
	}
}

// Peers returns a snapshot of live peers, best candidate first.
func (d *Discovery) Peers() []Peer {
	d.mu.Lock()
	defer d.mu.Unlock()
	cutoff := time.Now().Add(-peerTTL)
	out := make([]Peer, 0, len(d.peers))
	for id, p := range d.peers {
		if p.LastSeen.Before(cutoff) {
			delete(d.peers, id)
			continue
		}
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Playing != out[j].Playing {
			return out[i].Playing
		}
		if out[i].Gen != out[j].Gen {
			return out[i].Gen > out[j].Gen
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (d *Discovery) beaconLoop() {
	defer d.wg.Done()
	d.sendAnnounce()
	ticker := time.NewTicker(announceEvery)
	defer ticker.Stop()
	for {
		select {
		case <-d.stop:
			return
		case <-ticker.C:
			d.sendAnnounce()
		}
	}
}

func (d *Discovery) sendAnnounce() {
	if d.conn == nil {
		return
	}
	body, err := json.Marshal(d.SelfAnnounce())
	if err != nil {
		return
	}
	for _, dst := range d.broadcastTargets() {
		_, _ = d.conn.WriteToUDP(body, dst)
	}
}

// broadcastTargets covers each interface's directed broadcast plus loopback so
// instances on one machine still see each other during development.
func (d *Discovery) broadcastTargets() []*net.UDPAddr {
	targets := make([]*net.UDPAddr, 0, 4)
	seen := make(map[string]bool)
	add := func(ip net.IP) {
		if ip == nil || ip.IsUnspecified() {
			return
		}
		a := &net.UDPAddr{IP: ip, Port: d.Port}
		key := a.String()
		if seen[key] {
			return
		}
		seen[key] = true
		targets = append(targets, a)
	}

	ifaces, err := net.Interfaces()
	if err == nil {
		for _, ifa := range ifaces {
			if ifa.Flags&net.FlagUp == 0 || ifa.Flags&net.FlagBroadcast == 0 {
				continue
			}
			addrs, err := ifa.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipnet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				ip4 := ipnet.IP.To4()
				if ip4 == nil {
					continue
				}
				mask := net.IP(ipnet.Mask).To4()
				if mask == nil {
					continue
				}
				bcast := make(net.IP, 4)
				for i := 0; i < 4; i++ {
					bcast[i] = ip4[i] | ^mask[i]
				}
				add(bcast)
			}
		}
	}
	add(net.IPv4(127, 0, 0, 1))
	return targets
}

func (d *Discovery) readLoop() {
	defer d.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, src, err := d.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-d.stop:
				return
			default:
				continue
			}
		}
		var a Announce
		if json.Unmarshal(buf[:n], &a) != nil || a.Magic != discoveryMagic {
			continue
		}
		if a.ID == "" || a.ID == d.ID {
			continue
		}
		changed := d.upsert(a, src)
		if changed && d.OnPeers != nil {
			d.OnPeers(d.Peers())
		}
		d.replyUnicast(src)
	}
}

// replyUnicast answers a beacon with our own, directly to the sender. Wi-Fi
// drivers and AP isolation can drop broadcast in one direction only; a unicast
// echo makes discovery reliable regardless of which way broadcasts get through.
func (d *Discovery) replyUnicast(src *net.UDPAddr) {
	if d.conn == nil || src == nil {
		return
	}
	host := src.IP.String()
	d.mu.Lock()
	last, ok := d.replied[host]
	if ok && time.Since(last) < 2*time.Second {
		d.mu.Unlock()
		return
	}
	d.replied[host] = time.Now()
	body, err := json.Marshal(d.makeAnnounceLocked())
	d.mu.Unlock()
	if err != nil {
		return
	}
	_, _ = d.conn.WriteToUDP(body, &net.UDPAddr{IP: src.IP, Port: d.Port})
}

func (d *Discovery) upsert(a Announce, src *net.UDPAddr) bool {
	// Prefer the address the device advertises for itself; fall back to the
	// packet source for older peers that do not send one.
	host := a.IP
	if host == "" {
		host = src.IP.String()
	}
	addr := net.JoinHostPort(host, fmt.Sprint(a.TCPPort))

	d.mu.Lock()
	prev, existed := d.peers[a.ID]
	changed := !existed || prev.Playing != a.Playing || prev.Gen != a.Gen ||
		prev.TCPPort != a.TCPPort || prev.Name != a.Name || prev.Addr != addr
	d.peers[a.ID] = &Peer{Announce: a, Addr: addr, LastSeen: time.Now()}
	d.mu.Unlock()
	return changed
}

// pickLocalIP chooses the address we advertise: the first real LAN interface
// with a broadcast domain, skipping tunnels, loopback and link-local.
func pickLocalIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	best := ""
	for _, ifa := range ifaces {
		if ifa.Flags&net.FlagUp == 0 || ifa.Flags&net.FlagLoopback != 0 {
			continue
		}
		if ifa.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := ifa.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || ip4.IsLinkLocalUnicast() {
				continue
			}
			if best == "" || isPrivateIPv4(ip4) {
				best = ip4.String()
			}
		}
	}
	return best
}

func isPrivateIPv4(ip net.IP) bool {
	return ip[0] == 10 ||
		(ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31) ||
		(ip[0] == 192 && ip[1] == 168)
}
