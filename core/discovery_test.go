// Copyright (c) 2026 CoResound contributors.

package core

import (
	"testing"
	"time"
)

func TestAnnouncePriority(t *testing.T) {
	idle := Announce{ID: "a", Playing: false, Gen: 9}
	playing := Announce{ID: "b", Playing: true, Gen: 1}
	if !playing.Better(idle) {
		t.Fatal("a device that is playing must outrank an idle one regardless of gen")
	}
	if idle.Better(playing) {
		t.Fatal("idle must not outrank playing")
	}

	older := Announce{ID: "a", Playing: true, Gen: 2}
	newer := Announce{ID: "b", Playing: true, Gen: 3}
	if !newer.Better(older) {
		t.Fatal("higher claim generation must win")
	}

	sameGenLow := Announce{ID: "a", Playing: true, Gen: 5}
	sameGenHigh := Announce{ID: "b", Playing: true, Gen: 5}
	if !sameGenHigh.Better(sameGenLow) {
		t.Fatal("ties must break on device id so every node agrees")
	}
	// The relation must be antisymmetric, otherwise two nodes could both
	// believe they should own the stream.
	if sameGenLow.Better(sameGenHigh) {
		t.Fatal("tie-break must not be symmetric")
	}
}

func TestPeersSortedAndExpired(t *testing.T) {
	d := NewDiscovery("self", "self", 8900)
	d.peers["p1"] = &Peer{Announce: Announce{ID: "p1", Playing: false, Gen: 1}, Addr: "1.1.1.1:8900", LastSeen: time.Now()}
	d.peers["p2"] = &Peer{Announce: Announce{ID: "p2", Playing: true, Gen: 2}, Addr: "2.2.2.2:8900", LastSeen: time.Now()}
	d.peers["stale"] = &Peer{Announce: Announce{ID: "stale", Playing: true, Gen: 99}, Addr: "3.3.3.3:8900", LastSeen: time.Now().Add(-time.Minute)}

	got := d.Peers()
	if len(got) != 2 {
		t.Fatalf("stale peer not pruned: %d peers", len(got))
	}
	if got[0].ID != "p2" {
		t.Fatalf("playing peer should sort first, got %s", got[0].ID)
	}
}

func TestNextGenBeatsEveryPeer(t *testing.T) {
	d := NewDiscovery("self", "self", 8900)
	d.SetPlaying(true, 4)
	d.peers["x"] = &Peer{Announce: Announce{ID: "x", Playing: true, Gen: 11}, LastSeen: time.Now()}
	if gen := d.NextGen(); gen != 12 {
		t.Fatalf("NextGen = %d, want 12", gen)
	}
}
