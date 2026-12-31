package bridge

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/threefoldfoundation/tft/bridges/stellar-evm/contracts/tokenv1"
)

// mintSignatures collects the signatures of one mint in the order of the contract signers
type mintSignatures struct {
	signers []common.Address
	hash    []byte // what the signers sign, as the contract checks it
	ordered []tokenv1.Signature
	count   int
}

func newMintSignatures(signers []common.Address, receiver common.Address, amount *big.Int, txID string) (*mintSignatures, error) {
	data, err := AbiEncodeArgs(receiver, amount, txID)
	if err != nil {
		return nil, err
	}
	return &mintSignatures{
		signers: signers,
		hash:    crypto.Keccak256([]byte(EthMessagePrefix), data),
		ordered: make([]tokenv1.Signature, len(signers)),
	}, nil
}

// add puts a signature in the slot of the signer it recovers to. It refuses a signature the contract
// does not count: malformed, not of a contract signer, or of a signer that already signed. A wrong
// signature in a slot reverts the whole mint.
func (m *mintSignatures) add(sig tokenv1.Signature) error {
	v := sig.V - 27
	if !crypto.ValidateSignatureValues(v, new(big.Int).SetBytes(sig.R[:]), new(big.Int).SetBytes(sig.S[:]), true) {
		return errors.New("malformed signature")
	}
	pubkey, err := crypto.SigToPub(m.hash, append(append(sig.R[:], sig.S[:]...), v))
	if err != nil {
		return err
	}
	address := crypto.PubkeyToAddress(*pubkey)
	for i, signer := range m.signers {
		if signer != address {
			continue
		}
		if m.ordered[i].V != 0 {
			return fmt.Errorf("signer %s already signed", address)
		}
		m.ordered[i] = sig
		m.count++
		return nil
	}
	return fmt.Errorf("%s is not a signer of the contract", address)
}
