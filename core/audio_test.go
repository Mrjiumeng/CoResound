package core

import "testing"

func TestCorrectionPlanner(t *testing.T) {
	p := DefaultCorrectionPlanner()

	if got := p.Plan(1000, 48000, false); got.IsCorrecting() {
		t.Fatalf("error below engage threshold should not correct: %+v", got)
	}
	if got := p.Plan(4000, 48000, false); got.DropEveryNFrames == 0 {
		t.Fatalf("positive error should drop frames: %+v", got)
	}
	if got := p.Plan(-4000, 48000, false); got.InsertEveryNFrames == 0 {
		t.Fatalf("negative error should insert frames: %+v", got)
	}
	if got := p.Plan(600_000, 48000, false); !got.Reanchor {
		t.Fatalf("huge error should reanchor: %+v", got)
	}
	if got := p.Plan(2000, 48000, true); !got.IsCorrecting() {
		t.Fatalf("hysteresis should keep correcting: %+v", got)
	}
}

func TestResampleFramesKeepsOutputLength(t *testing.T) {
	const frames, channels = 100, 2
	src := make([]float32, (frames+5)*channels)
	for i := range src {
		src[i] = float32(i) / 1000.0
	}

	out, err := ResampleFrames(src, frames, channels, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != frames*channels {
		t.Fatalf("output length = %d, want %d", len(out), frames*channels)
	}

	out2, err := ResampleFrames(src[:frames*channels], frames, channels, -5)
	if err != nil {
		t.Fatal(err)
	}
	if len(out2) != frames*channels {
		t.Fatalf("insert output length = %d", len(out2))
	}
}

func TestChunkQueueOrderingAndLateDrop(t *testing.T) {
	q := NewChunkQueue()
	q.Insert(ScheduledChunk{PlayTimeUS: 300, Generation: 1})
	q.Insert(ScheduledChunk{PlayTimeUS: 100, Generation: 2})
	q.Insert(ScheduledChunk{PlayTimeUS: 200, Generation: 3})

	due := q.Due(150, 50)
	if len(due) != 2 {
		t.Fatalf("expected 2 due chunks, got %d", len(due))
	}
	if due[0].Generation != 2 || due[1].Generation != 3 {
		t.Fatalf("chunks not ordered by play time: %+v", due)
	}
	if q.Dropped != 0 {
		t.Fatalf("unexpected drops: %d", q.Dropped)
	}

	late := q.Due(1000, 50)
	if len(late) != 0 || q.Dropped != 1 {
		t.Fatalf("late chunk not dropped: due=%d dropped=%d", len(late), q.Dropped)
	}
}
