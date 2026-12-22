package bridge

import (
	"fmt"
	"time"
)

const (
	// withdrawScanChunk bounds the block range of a single eth_getLogs call, a common provider limit
	withdrawScanChunk = 5000
	// withdrawScanOverlap is how many blocks before the last head seen a catch-up scan starts again,
	// to cover skew between the head and log streams and short reorgs. It is also subtracted from the
	// saved height at startup.
	withdrawScanOverlap = 1000
	// watchStartMargin is how many blocks before the head a log subscription starts, above the
	// finality depth of ETH and BSC, so a reorg right after subscribing cannot hide a withdraw
	watchStartMargin = 128
	// ethCallTimeout bounds a single call to the eth node
	ethCallTimeout = time.Minute
	// MaxWithdrawAge is how old a withdraw may be to still be scanned or signed. Double payouts are
	// prevented by looking up the withdraw memo in the bridge account history on Horizon, and public
	// Horizon servers only keep about a year of history.
	MaxWithdrawAge = 60 * 24 * time.Hour
)

// ErrWithdrawTooOld is returned when a withdraw block is older than MaxWithdrawAge
var ErrWithdrawTooOld = fmt.Errorf("withdraw block is older than %d days", int(MaxWithdrawAge.Hours()/24))

// blockRange is an inclusive range of block numbers
type blockRange struct {
	from, to uint64
}

// chunkRanges splits the inclusive range start..end in contiguous ranges of at most size blocks.
// It returns nothing when start > end.
func chunkRanges(start, end, size uint64) []blockRange {
	var ranges []blockRange
	for from := start; from <= end; {
		to := end
		if end-from >= size {
			to = from + size - 1
		}
		ranges = append(ranges, blockRange{from, to})
		if to == end {
			break
		}
		from = to + 1
	}
	return ranges
}

// watchStart returns the block a log subscription should start at for the given head
func watchStart(head uint64) uint64 {
	if head < watchStartMargin {
		return 0
	}
	return head - watchStartMargin
}

// withdrawStart decides from which block to scan withdraws at startup, given the current head, the saved
// height (0 if nothing was saved) and the --rescanHeight (0 if not given). A saved height above the head
// is kept: the node is behind, and withdrawScanState.checkHead waits until it caught up.
func withdrawStart(head, saved uint64, rescan int64) (uint64, error) {
	if rescan != 0 {
		if rescan <= EthBlockDelay {
			return 0, fmt.Errorf("--rescanHeight must be higher than %d", EthBlockDelay)
		}
		if uint64(rescan) > head {
			return 0, fmt.Errorf("--rescanHeight %d is above the current block %d", rescan, head)
		}
		return uint64(rescan) - EthBlockDelay, nil
	}
	if saved == 0 {
		return head, nil
	}
	if saved <= withdrawScanOverlap {
		// not 0: the genesis block has no logs, and its timestamp often fails the age check
		return 1, nil
	}
	return saved - withdrawScanOverlap, nil
}

// heightToSave returns the height to save for a restart: the head, or the block of the oldest withdraw
// that is not paid yet, so a restart finds that withdraw again.
func heightToSave(head uint64, pending map[string]WithdrawEvent) uint64 {
	height := head
	for _, we := range pending {
		if we.blockHeight < height {
			height = we.blockHeight
		}
	}
	return height
}

// checkBlockAge returns an error wrapping ErrWithdrawTooOld if a block with the given time is older than maxAge at now
func checkBlockAge(block uint64, blockTime, now time.Time, maxAge time.Duration) error {
	if age := now.Sub(blockTime); age > maxAge {
		return fmt.Errorf("%w: block %d is %d days old", ErrWithdrawTooOld, block, int(age.Hours()/24))
	}
	return nil
}

// withdrawScanState tracks the first block whose withdraw events may not have been delivered yet.
// It is only used from the event.Resubscribe callback, which never runs concurrently with itself.
type withdrawScanState struct {
	scanFrom uint64
	live     bool
}

// beginSubscribe is called each time the withdraw subscription is (re)opened, with the last head
// received from the node. If the previous subscription was live, its events were delivered up to
// about that head (heads and logs share one rpc connection, so the head stops when the logs stop),
// so the scan start moves up to it minus withdrawScanOverlap. A subscription that never became live
// does not move it, so failing resubscribes never skip blocks. It returns the block to scan from.
func (s *withdrawScanState) beginSubscribe(lastHead uint64) uint64 {
	if s.live {
		s.live = false
		if lastHead > s.scanFrom+withdrawScanOverlap {
			s.scanFrom = lastHead - withdrawScanOverlap
		}
	}
	return s.scanFrom
}

// checkHead returns an error if the node is so far behind the scan start that it must still be syncing.
// Going live then would skip the blocks the node jumps over while it catches up.
func (s *withdrawScanState) checkHead(head uint64) error {
	if head+withdrawScanOverlap < s.scanFrom {
		return fmt.Errorf("node head %d is behind the withdraw scan start %d, waiting for it to sync", head, s.scanFrom)
	}
	return nil
}

// scanned records that all blocks before next have been scanned, also after a partial scan
func (s *withdrawScanState) scanned(next uint64) {
	if next > s.scanFrom {
		s.scanFrom = next
	}
}

// setLive records that the subscription is open and the catch-up scan finished
func (s *withdrawScanState) setLive() {
	s.live = true
}
