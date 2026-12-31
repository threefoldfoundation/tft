package bridge

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
)

var (
	goodSigner    = common.HexToAddress("0x01")
	refusedSigner = common.HexToAddress("0x02")
)

// answer is what a peer answers after delay
type answer struct {
	who   common.Address
	delay time.Duration
	err   error
}

// signMint runs SignMint with peers that answer as given. It returns the answers accept saw.
func signMint(required int64, answers map[peer.ID]answer) (seen []common.Address, took time.Duration, err error) {
	s := &SignersClient{askMint: func(ctx context.Context, id peer.ID, _ EthSignRequest) (*EthSignResponse, error) {
		a := answers[id]
		select {
		case <-time.After(a.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if a.err != nil {
			return nil, a.err
		}
		return &EthSignResponse{Who: a.who}, nil
	}}
	for id := range answers {
		s.peers = append(s.peers, id)
	}
	start := time.Now()
	err = s.SignMint(context.Background(), EthSignRequest{RequiredSignatures: required}, func(r EthSignResponse) error {
		seen = append(seen, r.Who)
		if r.Who == refusedSigner {
			return errors.New("refused")
		}
		return nil
	})
	return seen, time.Since(start), err
}

func TestSignMintClientAsksCosigners(t *testing.T) {
	if NewSignersClient(nil, nil, nil, nil).askMint == nil {
		t.Fatal("a new signers client can not ask for mint signatures")
	}
}

func TestSignMintCountsOnlyAccepted(t *testing.T) {
	seen, _, err := signMint(2, map[peer.ID]answer{
		"a": {who: refusedSigner}, "b": {who: goodSigner}, "c": {who: goodSigner, delay: 300 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 {
		t.Fatalf("%d answers seen, want 3: the refused one does not count", len(seen))
	}
}

func TestSignMintStopsAtRequired(t *testing.T) {
	seen, took, err := signMint(1, map[peer.ID]answer{"a": {who: goodSigner}, "b": {who: goodSigner, delay: 3 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || took > time.Second {
		t.Fatalf("%d answers seen in %s, want 1 without waiting for the slow peer", len(seen), took)
	}
}

func TestSignMintNotEnough(t *testing.T) {
	_, took, err := signMint(2, map[peer.ID]answer{
		"a": {who: goodSigner}, "b": {err: errors.New("down")}, "c": {who: refusedSigner},
	})
	if err == nil || err.Error() != "required number of signatures is not met" {
		t.Fatalf("got error %v", err)
	}
	if took > 5*time.Second {
		t.Fatalf("took %s after all peers answered", took)
	}
}
