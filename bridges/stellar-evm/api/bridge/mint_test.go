package bridge

// Tests of mint with scripted cosigners against the real token contract on a simulated chain.

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/threefoldfoundation/tft/bridges/stellar-evm/contracts/tokenv1"
	tfeth "github.com/threefoldfoundation/tft/bridges/stellar-evm/eth"
	"github.com/threefoldfoundation/tft/bridges/stellar-evm/internal/fakeeth"
	"github.com/threefoldfoundation/tft/bridges/stellar-evm/stellar"
)

const (
	mintTxID    = "a3f1c2d4e5b60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	mintDeposit = 100 * stellar.Precision
	mintFee     = 2
	mintAmount  = mintDeposit - mintFee*stellar.Precision
)

var mintReceiver = common.HexToAddress("0x00000000000000000000000000000000000000aa")

// cosigner scripts the answer of one peer to a mint signing request
type cosigner struct {
	key   *ecdsa.PrivateKey
	delay time.Duration
	err   error
	who   *ecdsa.PrivateKey // claims to be the owner of this key, if set
}

type mintRig struct {
	*rig
	b                      *Bridge
	master, c1, c2, safety *ecdsa.PrivateKey

	peersMu sync.Mutex
	peers   map[peer.ID]cosigner
	asked   int
}

func address(key *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(key.PublicKey) }

func newKeys(t *testing.T, n int) []*ecdsa.PrivateKey {
	keys := make([]*ecdsa.PrivateKey, n)
	for i := range keys {
		key, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = key
	}
	return keys
}

// signMintAs signs like the signer server of a cosigner with this key
func signMintAs(t *testing.T, key *ecdsa.PrivateKey, receiver common.Address, amount int64, txID string) tokenv1.Signature {
	t.Helper()
	sig, err := (&BridgeContract{ethc: &EthClient{privateKey: key, address: address(key)}}).CreateTokenSignature(receiver, amount, txID)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

// newMintRig has a chain where master, c1 and c2 are the contract signers and all 3 have to sign.
// safety is not a contract signer.
func newMintRig(t *testing.T) *mintRig {
	keys := newKeys(t, 4)
	chain, err := fakeeth.NewChain(address(keys[0]))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := tfeth.GetEthNetworkConfiguration("hardhat")
	cfg.NetworkID = chain.Backend.Blockchain().Config().ChainID.Uint64()
	cfg.ContractAddress = chain.Contract
	m := &mintRig{rig: startRig(t, keys[0], cfg, chain), master: keys[0], c1: keys[1], c2: keys[2], safety: keys[3]}
	m.setSigners(3, m.master, m.c1, m.c2)
	m.b = &Bridge{bridgeContract: m.bc, config: &BridgeConfig{DepositFee: mintFee}, synced: true, signersClient: &SignersClient{}}
	m.b.signersClient.askMint = func(ctx context.Context, id peer.ID, req EthSignRequest) (*EthSignResponse, error) {
		m.peersMu.Lock()
		c := m.peers[id]
		m.asked++
		m.peersMu.Unlock()
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if c.err != nil {
			return nil, c.err
		}
		who := c.key
		if c.who != nil {
			who = c.who
		}
		return &EthSignResponse{Who: address(who), Signature: signMintAs(t, c.key, req.Receiver, req.Amount, req.TxId)}, nil
	}
	return m
}

func (m *mintRig) setSigners(required int64, keys ...*ecdsa.PrivateKey) {
	m.t.Helper()
	signers := make([]common.Address, len(keys))
	for i, key := range keys {
		signers[i] = address(key)
	}
	if err := m.chain.SetSigners(signers, required); err != nil {
		m.t.Fatal(err)
	}
}

// cosigners replaces the peers of the master
func (m *mintRig) cosigners(cosigners ...cosigner) {
	m.peersMu.Lock()
	defer m.peersMu.Unlock()
	m.asked = 0
	m.peers = map[peer.ID]cosigner{}
	m.b.signersClient.peers = nil
	for i, c := range cosigners {
		id := peer.ID(rune('a' + i))
		m.peers[id] = c
		m.b.signersClient.peers = append(m.b.signersClient.peers, id)
	}
}

func (m *mintRig) askedCount() int {
	m.peersMu.Lock()
	defer m.peersMu.Unlock()
	return m.asked
}

func (m *mintRig) mint() error {
	return m.b.mint(tfeth.ERC20Address(mintReceiver), big.NewInt(mintDeposit), mintTxID)
}

// signed returns the slots of the contract signers, signed by keys in that order. No signature for nil.
func (m *mintRig) signed(keys ...*ecdsa.PrivateKey) []tokenv1.Signature {
	slots := make([]tokenv1.Signature, len(keys))
	for i, key := range keys {
		if key != nil {
			slots[i] = signMintAs(m.t, key, mintReceiver, mintAmount, mintTxID)
		}
	}
	return slots
}

// submit calls BridgeContract.Mint
func (m *mintRig) submit(signatures []tokenv1.Signature) error {
	return m.bc.Mint(tfeth.ERC20Address(mintReceiver), big.NewInt(mintAmount), mintTxID, signatures)
}

// check checks if the deposit is minted, the balance of the receiver and the status of every sent transaction
func (m *mintRig) check(minted bool, statuses ...uint64) {
	m.t.Helper()
	known, err := m.chain.Token.IsMintID(nil, mintTxID)
	if err != nil {
		m.t.Fatal(err)
	}
	if known != minted {
		m.t.Errorf("minted on the contract: %v, want %v", known, minted)
	}
	balance, err := m.chain.Token.BalanceOf(nil, mintReceiver)
	if err != nil {
		m.t.Fatal(err)
	}
	want := int64(0)
	if minted {
		want = mintAmount
	}
	if balance.Int64() != want {
		m.t.Errorf("balance of the receiver %s, want %d", balance, want)
	}
	sent := m.chain.Sent()
	if len(sent) != len(statuses) {
		m.t.Fatalf("%d transactions sent, want %d", len(sent), len(statuses))
	}
	for i, tx := range sent {
		if status, mined := m.chain.Status(tx.Hash()); !mined || status != statuses[i] {
			m.t.Errorf("transaction %d: mined %v status %d, want status %d", i, mined, status, statuses[i])
		}
	}
}

func (m *mintRig) mintOK() {
	m.t.Helper()
	if err := m.mint(); err != nil {
		m.t.Fatalf("mint: %v", err)
	}
}

// a cosigner that can not sign mints answers first: its signature must not take the place of a real one
func TestMintNonSignerAnswersFirst(t *testing.T) {
	m := newMintRig(t)
	m.cosigners(cosigner{key: m.safety}, cosigner{key: m.c1}, cosigner{key: m.c2, delay: 300 * time.Millisecond})
	m.mintOK()
	m.check(true, 1)
}

func TestMintClaimedWhoIsNotTrusted(t *testing.T) {
	t.Run("signature of a non-signer that claims to be a signer", func(t *testing.T) {
		m := newMintRig(t)
		m.cosigners(cosigner{key: m.safety, who: m.c2}, cosigner{key: m.c1}, cosigner{key: m.c2, delay: 300 * time.Millisecond})
		m.mintOK()
		m.check(true, 1)
	})
	t.Run("signature of a signer with a wrong claim", func(t *testing.T) {
		m := newMintRig(t)
		m.cosigners(cosigner{key: m.c1, who: m.safety}, cosigner{key: m.c2})
		m.mintOK()
		m.check(true, 1)
	})
}

func TestMintDuplicateCosignerKey(t *testing.T) {
	m := newMintRig(t)
	m.cosigners(cosigner{key: m.c1}, cosigner{key: m.c1}, cosigner{key: m.c2, delay: 300 * time.Millisecond})
	m.mintOK()
	m.check(true, 1)
}

func TestMintNoQuorumSendsNothing(t *testing.T) {
	m := newMintRig(t)
	m.cosigners(cosigner{key: m.safety}, cosigner{key: m.c1}, cosigner{key: m.c2, err: errors.New("down")})
	if err := m.mint(); err == nil {
		t.Fatal("mint without enough signatures did not fail")
	}
	m.check(false)
	if nonce, _ := m.chain.Backend.PendingNonceAt(m.ctx, address(m.master)); nonce != 0 {
		t.Fatalf("nonce of the master %d, want 0", nonce)
	}
	m.cosigners(cosigner{key: m.safety}, cosigner{key: m.c1}, cosigner{key: m.c2})
	m.mintOK()
	m.check(true, 1)
}

func TestMintMasterNotASigner(t *testing.T) {
	m := newMintRig(t)
	m.setSigners(2, m.c1, m.c2)
	m.cosigners(cosigner{key: m.c1}, cosigner{key: m.c2, err: errors.New("down")})
	if err := m.mint(); err == nil {
		t.Fatal("mint without enough signatures did not fail")
	}
	m.check(false)
	m.cosigners(cosigner{key: m.c1}, cosigner{key: m.c2, delay: 300 * time.Millisecond})
	m.mintOK()
	m.check(true, 1)
}

func TestMintOneSignatureMissing(t *testing.T) {
	m := newMintRig(t)
	m.setSigners(2, m.master, m.c1)
	m.cosigners(cosigner{key: m.c1})
	m.mintOK()
	m.check(true, 1)
}

func TestMintMasterOnly(t *testing.T) {
	m := newMintRig(t)
	m.setSigners(1, m.master)
	m.cosigners(cosigner{key: m.c1})
	m.mintOK()
	m.check(true, 1)
	if n := m.askedCount(); n != 0 {
		t.Fatalf("%d cosigners asked, want 0", n)
	}
}

func TestMintKnownTxIDIsSkipped(t *testing.T) {
	m := newMintRig(t)
	m.cosigners(cosigner{key: m.c1}, cosigner{key: m.c2})
	m.mintOK()
	m.cosigners(cosigner{key: m.c1}, cosigner{key: m.c2})
	m.mintOK()
	m.check(true, 1)
	if n := m.askedCount(); n != 0 {
		t.Fatalf("%d cosigners asked for a known mint, want 0", n)
	}
}

func TestMintFailingCallIsNotSent(t *testing.T) {
	m := newMintRig(t)
	err := m.submit(m.signed(m.master, m.c1, nil))
	if err == nil || !strings.Contains(err.Error(), "InsufficientSignatures[2 3]") {
		t.Errorf("2 of 3 signatures: %v, want InsufficientSignatures[2 3]", err)
	}
	err = m.submit(m.signed(m.master, m.c1, m.safety))
	if err == nil || !strings.Contains(err.Error(), "InvalidSignature") {
		t.Errorf("wrong signature in a slot: %v, want InvalidSignature", err)
	}
	m.check(false)
}

// the call has to use the gas limit of the transaction, or it passes for a mint that runs out of gas
func TestMintOverGasLimitNotSent(t *testing.T) {
	m := newMintRig(t)
	keys := newKeys(t, 40)
	m.setSigners(40, keys...)
	if err := m.submit(m.signed(keys...)); err == nil {
		t.Error("mint that needs more gas than the limit did not fail")
	}
	m.check(false)
}

// there is no receipt to wait for when the node refuses the transaction
func TestMintSendErrorIsReturned(t *testing.T) {
	m := newMintRig(t)
	m.chain.FailSend(errors.New("transaction refused"))
	signatures, done := m.signed(m.master, m.c1, m.c2), make(chan error, 1)
	go func() { done <- m.submit(signatures) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "transaction refused") {
			t.Fatalf("got %v, want the error of the node", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting after the node refused the transaction")
	}
	m.check(false)
}

func TestMintRevertedWhenMinedIsAnError(t *testing.T) {
	m := newMintRig(t)
	m.chain.BeforeMine(func() { m.setSigners(1, m.safety) })
	err := m.submit(m.signed(m.master, m.c1, m.c2))
	m.check(false, 0)
	if hash := m.chain.Sent()[0].Hash().Hex(); err == nil || !strings.Contains(err.Error(), hash) {
		t.Fatalf("reverted mint: %v, want an error with the transaction %s", err, hash)
	}
	m.setSigners(3, m.master, m.c1, m.c2)
	m.cosigners(cosigner{key: m.c1}, cosigner{key: m.c2})
	m.mintOK()
	m.check(true, 0, 1)
}

func TestMintAlreadyMintedMeanwhile(t *testing.T) {
	m := newMintRig(t)
	signatures := m.signed(m.master, m.c1, m.c2)
	m.chain.BeforeMine(func() {
		err := m.chain.AsOwner(func(opts *bind.TransactOpts) (*types.Transaction, error) {
			return m.chain.Token.MintTokens(opts, mintReceiver, big.NewInt(mintAmount), mintTxID, signatures)
		})
		if err != nil {
			t.Error(err)
		}
	})
	if err := m.submit(signatures); err == nil {
		t.Error("reverted mint did not fail")
	}
	m.mintOK()
	m.check(true, 0)
}

// two mints of one deposit in flight, like after a timeout of the first
func TestMintDuplicateInFlightMintsOnce(t *testing.T) {
	m := newMintRig(t)
	signatures := m.signed(m.master, m.c1, m.c2)
	m.chain.Hold()
	errs := make(chan error, 2)
	for i := 1; i <= 2; i++ {
		go func() { errs <- m.submit(signatures) }()
		m.wait(5*time.Second, "mint sent", func() bool { return len(m.chain.Sent()) == i })
	}
	m.chain.Mine()
	first, second := <-errs, <-errs
	if (first == nil) == (second == nil) {
		t.Errorf("results %v and %v, want one error", first, second)
	}
	m.check(true, 1, 0)
}
