package bridge

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestWithdrawChunkRanges(t *testing.T) {
	tests := []struct {
		name             string
		start, end, size uint64
		want             []blockRange
	}{
		{"start after end", 10, 9, 5, nil},
		{"single block", 7, 7, 5, []blockRange{{7, 7}}},
		{"exact chunk", 1, 5, 5, []blockRange{{1, 5}}},
		{"chunk plus one", 1, 6, 5, []blockRange{{1, 5}, {6, 6}}},
		{"several chunks", 100, 112, 5, []blockRange{{100, 104}, {105, 109}, {110, 112}}},
		{"near max uint64", ^uint64(0) - 2, ^uint64(0), 2, []blockRange{{^uint64(0) - 2, ^uint64(0) - 1}, {^uint64(0), ^uint64(0)}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := chunkRanges(tt.start, tt.end, tt.size)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("chunkRanges(%d, %d, %d) = %v, want %v", tt.start, tt.end, tt.size, got, tt.want)
			}
		})
	}
}

func TestWithdrawWatchStart(t *testing.T) {
	if got := watchStart(50); got != 0 {
		t.Fatalf("watchStart(50) = %d, want 0", got)
	}
	if got := watchStart(watchStartMargin); got != 0 {
		t.Fatalf("watchStart(margin) = %d, want 0", got)
	}
	if got := watchStart(10_000); got != 10_000-watchStartMargin {
		t.Fatalf("watchStart(10000) = %d", got)
	}
}

func TestWithdrawScanState(t *testing.T) {
	s := withdrawScanState{scanFrom: 1000}

	// first subscribe: nothing was live yet, start stays
	if got := s.beginSubscribe(50_000); got != 1000 {
		t.Fatalf("first subscribe scans from %d, want 1000", got)
	}
	// catch-up fails halfway: progress is kept
	s.scanned(6000)
	// retry while heads keep moving: not live before, so no jump ahead
	if got := s.beginSubscribe(60_000); got != 6000 {
		t.Fatalf("retry after failed scan scans from %d, want 6000", got)
	}
	// catch-up finishes and the subscription becomes live
	s.scanned(60_001)
	s.setLive()
	// the live subscription ends after the head reached 90_000
	if got := s.beginSubscribe(90_000); got != 90_000-withdrawScanOverlap {
		t.Fatalf("resubscribe after live scans from %d, want %d", got, 90_000-withdrawScanOverlap)
	}
	// a stale or zero head never moves the start back or forward
	s.setLive()
	if got := s.beginSubscribe(0); got != 90_000-withdrawScanOverlap {
		t.Fatalf("stale head moved the start to %d", got)
	}
	// scanned never moves backwards
	s.scanned(5)
	if s.scanFrom != 90_000-withdrawScanOverlap {
		t.Fatalf("scanned moved the start back to %d", s.scanFrom)
	}
}

func TestWithdrawCheckBlockAge(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if err := checkBlockAge(1, now.Add(-59*24*time.Hour), now, MaxWithdrawAge); err != nil {
		t.Fatalf("59 days old: unexpected error %v", err)
	}
	err := checkBlockAge(1, now.Add(-61*24*time.Hour), now, MaxWithdrawAge)
	if !errors.Is(err, ErrWithdrawTooOld) {
		t.Fatalf("61 days old: got %v, want ErrWithdrawTooOld", err)
	}
}

func TestWithdrawStart(t *testing.T) {
	const head = 100_000
	tests := []struct {
		name    string
		saved   uint64
		rescan  int64
		want    uint64
		wantErr bool
	}{
		{"nothing saved", 0, 0, head, false},
		{"saved below the overlap", 3, 0, 1, false},
		{"saved height", 90_000, 0, 90_000 - withdrawScanOverlap, false},
		{"saved above the head", 200_000, 0, 200_000 - withdrawScanOverlap, false},
		{"rescan wins over saved", 90_000, 50_000, 50_000 - EthBlockDelay, false},
		{"rescan too low", 90_000, EthBlockDelay, 0, true},
		{"negative rescan", 90_000, -5, 0, true},
		{"rescan above the head", 90_000, head + 1, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := withdrawStart(head, tt.saved, tt.rescan)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("withdrawStart(%d, %d, %d) = %d, %v, want %d, error %v", head, tt.saved, tt.rescan, got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestWithdrawCheckHead(t *testing.T) {
	s := withdrawScanState{scanFrom: 50_000}
	if err := s.checkHead(0); err == nil {
		t.Fatal("syncing node at head 0 was accepted")
	}
	if err := s.checkHead(50_000 - withdrawScanOverlap - 1); err == nil {
		t.Fatal("node behind the overlap was accepted")
	}
	for _, head := range []uint64{50_000 - withdrawScanOverlap, 50_000, 60_000} {
		if err := s.checkHead(head); err != nil {
			t.Fatalf("head %d refused: %v", head, err)
		}
	}
}

func TestWithdrawHeightToSave(t *testing.T) {
	if got := heightToSave(5000, nil); got != 5000 {
		t.Fatalf("nothing pending: saves %d, want the head 5000", got)
	}
	pending := map[string]WithdrawEvent{"a": {blockHeight: 3000}, "b": {blockHeight: 1200}, "c": {blockHeight: 4999}}
	if got := heightToSave(5000, pending); got != 1200 {
		t.Fatalf("three pending: saves %d, want the oldest 1200", got)
	}
	if got := heightToSave(5000, map[string]WithdrawEvent{"a": {blockHeight: 6000}}); got != 5000 {
		t.Fatalf("pending above the head: saves %d, want the head 5000", got)
	}
}
