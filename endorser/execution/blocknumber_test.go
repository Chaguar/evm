/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package execution

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/hyperledger/fabric-x-evm/common"
	"github.com/hyperledger/fabric-x-evm/endorser/api"
	"github.com/hyperledger/fabric-x-sdk/state"
)

// returnBlockNumber is init code returning block.number as a 32-byte word:
// NUMBER PUSH1 0 MSTORE PUSH1 32 PUSH1 0 RETURN.
var returnBlockNumber = []byte{0x43, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}

// fixedHeightSnapshotter reports a fixed latest height, as if blocks were committed.
type fixedHeightSnapshotter struct {
	*testVersionedDBSnapshotter
	height uint64
}

func (f *fixedHeightSnapshotter) BlockNumber(context.Context) (uint64, error) {
	return f.height, nil
}

// Snapshot pins a latest view to the fixed height, so the view reports it too.
func (f *fixedHeightSnapshotter) Snapshot(ctx context.Context) (ReadStore, error) {
	return f.SnapshotAt(ctx, f.height)
}

func newBlockNumberEngine(t *testing.T, dsn string, height uint64) *EVMEngine {
	t.Helper()
	backend, err := state.NewWriteDB(Channel, "file:"+dsn+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	kvs := &fixedHeightSnapshotter{testVersionedDBSnapshotter: &testVersionedDBSnapshotter{db: backend}, height: height}
	return NewEVMEngine(Namespace, kvs, EVMConfig{ChainConfig: common.BuildChainConfig(4011)}, false)
}

func TestExecute_UsesGatewayBlockNumber(t *testing.T) {
	eng := newBlockNumberEngine(t, "exec_blocknumber_execute", 3)

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	tx := types.NewContractCreation(0, big.NewInt(0), 100_000, big.NewInt(1), returnBlockNumber)
	signed, err := types.SignTx(tx, types.NewEIP155Signer(big.NewInt(4011)), key)
	if err != nil {
		t.Fatal(err)
	}

	res, err := eng.Execute(t.Context(), signed, 42, uint64(1_700_000_000))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != common.StatusOK {
		t.Fatalf("Status = %d, want OK", res.Status)
	}
	// The deployed code is the returned word, so it must appear among the writes.
	want := ethcommon.BigToHash(big.NewInt(42)).Bytes()
	for _, w := range res.RWS.Writes {
		if bytes.Equal(w.Value, want) {
			return
		}
	}
	t.Fatalf("no write with block.number 42 among %d writes", len(res.RWS.Writes))
}

func TestCall_BlockNumber(t *testing.T) {
	eng := newBlockNumberEngine(t, "exec_blocknumber_call", 7)

	for name, tc := range map[string]struct {
		arg  *big.Int
		want int64
	}{
		"latest":   {nil, 7},
		"explicit": {big.NewInt(5), 5},
		"pending":  {api.PendingBlock(), 8},
	} {
		t.Run(name, func(t *testing.T) {
			ret, _, err := eng.Call(t.Context(), ethereum.CallMsg{Data: returnBlockNumber}, tc.arg)
			if err != nil {
				t.Fatal(err)
			}
			if got := new(big.Int).SetBytes(ret); got.Int64() != tc.want {
				t.Fatalf("block.number = %s, want %d", got, tc.want)
			}
		})
	}
}

// latestOnlySnapshotter refuses a specific height, like the query-service store.
type latestOnlySnapshotter struct {
	*fixedHeightSnapshotter
}

func (l *latestOnlySnapshotter) SnapshotAt(context.Context, uint64) (ReadStore, error) {
	return nil, errors.New("only the latest state is served")
}

// The pending block reads the latest state, so it works on a store that cannot
// serve a specific height.
func TestCall_PendingReadsLatestState(t *testing.T) {
	eng := newBlockNumberEngine(t, "exec_blocknumber_pending", 7)
	eng.kvs = &latestOnlySnapshotter{eng.kvs.(*fixedHeightSnapshotter)}

	ret, _, err := eng.Call(t.Context(), ethereum.CallMsg{Data: returnBlockNumber}, api.PendingBlock())
	if err != nil {
		t.Fatal(err)
	}
	if got := new(big.Int).SetBytes(ret); got.Int64() != 8 {
		t.Fatalf("block.number = %s, want 8", got)
	}
}

// heightlessSnapshotter opens views that don't report their height, like the
// query-service store, so the engine falls back to the store's height.
type heightlessSnapshotter struct {
	*fixedHeightSnapshotter
}

type heightlessSnapshot struct{ ReadStore }

func (h *heightlessSnapshotter) Snapshot(ctx context.Context) (ReadStore, error) {
	snap, err := h.fixedHeightSnapshotter.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	return heightlessSnapshot{snap}, nil
}

// A latest view that doesn't report its height runs at the store's height.
func TestCall_LatestFallsBackToStoreHeight(t *testing.T) {
	eng := newBlockNumberEngine(t, "exec_blocknumber_heightless", 7)
	eng.kvs = &heightlessSnapshotter{eng.kvs.(*fixedHeightSnapshotter)}

	for name, tc := range map[string]struct {
		arg  *big.Int
		want int64
	}{
		"latest":  {nil, 7},
		"pending": {api.PendingBlock(), 8},
	} {
		t.Run(name, func(t *testing.T) {
			ret, _, err := eng.Call(t.Context(), ethereum.CallMsg{Data: returnBlockNumber}, tc.arg)
			if err != nil {
				t.Fatal(err)
			}
			if got := new(big.Int).SetBytes(ret); got.Int64() != tc.want {
				t.Fatalf("block.number = %s, want %d", got, tc.want)
			}
		})
	}
}
