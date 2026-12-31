package bridge

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/threefoldfoundation/tft/bridges/stellar-evm/contracts/tokenv1"
)

func testSignatures(t *testing.T, keys ...*ecdsa.PrivateKey) *mintSignatures {
	t.Helper()
	signers := make([]common.Address, len(keys))
	for i, key := range keys {
		signers[i] = address(key)
	}
	m, err := newMintSignatures(signers, mintReceiver, big.NewInt(mintAmount), mintTxID)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func testSignature(t *testing.T, key *ecdsa.PrivateKey) tokenv1.Signature {
	return signMintAs(t, key, mintReceiver, mintAmount, mintTxID)
}

// highS returns the other signature that recovers to the same signer, the contract refuses it
func highS(sig tokenv1.Signature) tokenv1.Signature {
	s := new(big.Int).Sub(crypto.S256().Params().N, new(big.Int).SetBytes(sig.S[:]))
	s.FillBytes(sig.S[:])
	sig.V = 27 + 28 - sig.V
	return sig
}

// malformed returns signatures made from a valid one that the contract does not accept
func malformed(sig tokenv1.Signature) map[string]tokenv1.Signature {
	return map[string]tokenv1.Signature{
		"zero":   {},
		"V 0":    {V: 0, R: sig.R, S: sig.S},
		"V 1":    {V: 1, R: sig.R, S: sig.S},
		"V 29":   {V: 29, R: sig.R, S: sig.S},
		"zero R": {V: sig.V, S: sig.S},
		"zero S": {V: sig.V, R: sig.R},
		"high S": highS(sig),
	}
}

func TestMintSignaturesOrder(t *testing.T) {
	keys := newKeys(t, 4)
	m := testSignatures(t, keys...)
	for _, i := range []int{3, 0, 2} {
		if err := m.add(testSignature(t, keys[i])); err != nil {
			t.Fatalf("signature of signer %d: %v", i, err)
		}
	}
	if m.count != 3 {
		t.Errorf("count %d, want 3", m.count)
	}
	for i, key := range keys {
		want := testSignature(t, key)
		if i == 1 {
			want = tokenv1.Signature{}
		}
		if m.ordered[i] != want {
			t.Errorf("slot %d does not hold what signer %d signed", i, i)
		}
	}
}

// refused checks that add refuses sig and changes nothing
func refused(t *testing.T, m *mintSignatures, what string, sig tokenv1.Signature) {
	t.Helper()
	count, ordered := m.count, append([]tokenv1.Signature{}, m.ordered...)
	if err := m.add(sig); err == nil {
		t.Errorf("%s: accepted", what)
	}
	if m.count != count {
		t.Errorf("%s: count went from %d to %d", what, count, m.count)
	}
	for i := range ordered {
		if m.ordered[i] != ordered[i] {
			t.Errorf("%s: slot %d changed", what, i)
		}
	}
}

func TestMintSignaturesRefuseNonSigner(t *testing.T) {
	keys := newKeys(t, 3)
	refused(t, testSignatures(t, keys[:2]...), "signature of a non-signer", testSignature(t, keys[2]))
}

func TestMintSignaturesRefuseDuplicate(t *testing.T) {
	keys := newKeys(t, 2)
	m := testSignatures(t, keys...)
	if err := m.add(testSignature(t, keys[0])); err != nil {
		t.Fatal(err)
	}
	refused(t, m, "second signature of a signer", testSignature(t, keys[0]))
}

func TestMintSignaturesRefuseOtherMessage(t *testing.T) {
	keys := newKeys(t, 2)
	m := testSignatures(t, keys...)
	refused(t, m, "other amount", signMintAs(t, keys[0], mintReceiver, mintAmount+1, mintTxID))
	refused(t, m, "other receiver", signMintAs(t, keys[0], common.HexToAddress("0xbb"), mintAmount, mintTxID))
	refused(t, m, "other txid", signMintAs(t, keys[0], mintReceiver, mintAmount, mintTxID[1:]+"0"))
}

func TestMintSignaturesRefuseMalformed(t *testing.T) {
	keys := newKeys(t, 2)
	m := testSignatures(t, keys...)
	for name, sig := range malformed(testSignature(t, keys[0])) {
		refused(t, m, name, sig)
	}
}

// add must accept exactly the signatures the contract accepts
func TestMintSignaturesMatchContract(t *testing.T) {
	r := newMintRig(t)
	r.setSigners(1, r.c1, r.c2)
	valid := testSignature(t, r.c1)
	cases := malformed(valid)
	cases["valid"] = valid
	cases["non-signer"] = testSignature(t, r.safety)
	cases["other message"] = signMintAs(t, r.c1, mintReceiver, mintAmount+1, mintTxID)
	for name, sig := range cases {
		var res []interface{}
		slots := []tokenv1.Signature{sig, {}}
		call := (&tokenv1.TokenRaw{Contract: r.chain.Token}).Call(nil, &res, "mintTokens", mintReceiver, big.NewInt(mintAmount), mintTxID, slots)
		add := testSignatures(t, r.c1, r.c2).add(sig)
		if (call == nil) != (add == nil) {
			t.Errorf("%s: the contract says %v, add says %v", name, call, add)
		}
		if (name == "valid") != (call == nil) {
			t.Errorf("%s: the contract says %v", name, call)
		}
	}
}
