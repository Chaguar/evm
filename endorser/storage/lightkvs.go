/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"

	"github.com/hyperledger/fabric-lib-go/common/flogging"
	"github.com/hyperledger/fabric-x-sdk/blocks"
	"github.com/hyperledger/fabric-x-sdk/state"
)

var logger = flogging.MustGetLogger("endorser.storage.lightkvs")

// KVS is a versioned world-state store: snapshot reads, block handling, and
// lifecycle management.
type KVS = state.KVS

// Revertible is implemented by stores that can roll back to an earlier block,
// for Hardhat's evm_revert on a testnode.
type Revertible interface {
	BlockNumber(ctx context.Context) (uint64, error)
	RevertToBlock(blockNumber uint64) error
}

// LightKVS is an in-memory versioned key-value store with snapshot isolation
// and a bounded history of past blocks. It supports concurrent readers and a
// single writer.
//
// A read at a past block gets the newest retained snapshot at or below it;
// below the window it fails with state.ErrHistoryUnavailable.
//
// RevertToBlock rolls values and versions back. Use it only together with the
// ledger that validates the read sets, to the same block (testimpl.EvmAPI.Revert
// does both): a real committer never rolls back.
type LightKVS struct {
	// current is the latest snapshot; readers load it without locking.
	current atomic.Pointer[snapshot]

	// mu guards history and count.
	mu sync.Mutex
	// history holds past snapshots oldest first; the first count are in use.
	history []*snapshot
	count   int
}

// snapshot is an immutable view of the store after a block. Snapshots share
// unchanged values.
type snapshot struct {
	blockNumber uint64
	data        map[string]*valueVersion
	// placeholder marks the empty snapshot before the first block, to tell it
	// apart from a real block 0.
	placeholder bool
}

// valueVersion is a stored value with the write that produced it.
type valueVersion struct {
	value    []byte
	blockNum uint64
	txNum    uint64
	version  uint64
	txID     string
	isDelete bool
}

// write is one key's write from a block.
type write struct {
	key      string
	value    []byte // nil is a valid value
	blockNum uint64
	txNum    uint64
	txID     string
	isDelete bool
}

// snapshotReader is a state.Snapshot over one snapshot.
type snapshotReader struct {
	snap *snapshot
}

// NewLightKVS creates an empty store that keeps historySize past blocks.
// historySize <= 0 keeps none.
func NewLightKVS(historySize int) *LightKVS {
	kvs := &LightKVS{history: make([]*snapshot, max(historySize, 0))}
	kvs.current.Store(&snapshot{data: map[string]*valueVersion{}, placeholder: true})
	return kvs
}

// Snapshot implements state.Snapshotter.
func (kvs *LightKVS) Snapshot(context.Context) (state.Snapshot, error) {
	return &snapshotReader{snap: kvs.current.Load()}, nil
}

// SnapshotAt implements state.Snapshotter. A block at or past the tip gets
// the tip.
func (kvs *LightKVS) SnapshotAt(_ context.Context, block uint64) (state.Snapshot, error) {
	cur := kvs.current.Load()
	if block >= cur.blockNumber {
		return &snapshotReader{snap: cur}, nil
	}
	kvs.mu.Lock()
	defer kvs.mu.Unlock()
	if i := kvs.find(block); i >= 0 {
		return &snapshotReader{snap: kvs.history[i]}, nil
	}
	return nil, fmt.Errorf("%w: block %d", state.ErrHistoryUnavailable, block)
}

// find returns the index of the newest history entry at or below block, or -1.
// History is ordered by block number. Callers hold mu.
func (kvs *LightKVS) find(block uint64) int {
	for i := kvs.count - 1; i >= 0; i-- {
		if kvs.history[i].blockNumber <= block {
			return i
		}
	}
	return -1
}

// Get implements blocks.RecordGetter, reading the latest state.
func (kvs *LightKVS) Get(namespace, key string) (*blocks.WriteRecord, error) {
	return (&snapshotReader{snap: kvs.current.Load()}).Get(namespace, key)
}

// Get implements state.Snapshot.
func (r *snapshotReader) Get(namespace, key string) (*blocks.WriteRecord, error) {
	if r.snap == nil {
		return nil, errors.New("reader is closed")
	}
	vv, ok := r.snap.data[namespace+":"+key]
	if !ok {
		return nil, nil
	}
	return &blocks.WriteRecord{
		Namespace: namespace,
		Key:       key,
		BlockNum:  vv.blockNum,
		TxNum:     vv.txNum,
		Version:   vv.version,
		Value:     vv.value,
		IsDelete:  vv.isDelete,
		TxID:      vv.txID,
	}, nil
}

// Close releases the snapshot.
func (r *snapshotReader) Close() error {
	r.snap = nil
	return nil
}

// Handle implements blocks.BlockHandler, applying a block's valid writes
// atomically. Blocks below the tip are skipped. A redelivery of the tip is
// checked against what is stored: applying it again would bump versions twice.
func (kvs *LightKVS) Handle(_ context.Context, b blocks.Block) error {
	cur := kvs.current.Load()
	if !cur.placeholder && b.Number < cur.blockNumber {
		logger.Debugf("block %d skipped (current %d)", b.Number, cur.blockNumber)
		return nil
	}

	var writes []write
	for _, tx := range b.Transactions {
		if !tx.Valid() {
			logger.Warnf("block %d: tx %s invalid, status %s, reason %q", b.Number, tx.ID, tx.Status, tx.Reason)
			continue
		}
		for _, ns := range tx.NsRWS {
			for _, w := range ns.RWS.Writes {
				writes = append(writes, write{
					key:      ns.Namespace + ":" + w.Key,
					value:    w.Value,
					blockNum: b.Number,
					txNum:    uint64(tx.Number),
					txID:     tx.ID,
					isDelete: w.IsDelete,
				})
			}
		}
	}

	if !cur.placeholder && b.Number == cur.blockNumber {
		if err := verifyReplay(cur, writes); err != nil {
			logger.Warnf("block %d replay mismatch: %v", b.Number, err)
			return err
		}
		return nil
	}

	kvs.applyBlock(b.Number, writes)
	return nil
}

// applyBlock makes a new snapshot at blockNum and moves the current one into
// history, forgetting the oldest when it is full. It also runs for a block
// without writes, so the height follows the ledger.
func (kvs *LightKVS) applyBlock(blockNum uint64, writes []write) {
	kvs.mu.Lock()
	defer kvs.mu.Unlock()

	old := kvs.current.Load()
	if len(kvs.history) > 0 {
		if kvs.count == len(kvs.history) {
			copy(kvs.history, kvs.history[1:])
			kvs.count--
		}
		kvs.history[kvs.count] = old
		kvs.count++
	}
	kvs.current.Store(&snapshot{blockNumber: blockNum, data: applyWrites(old.data, writes)})
}

// applyWrites returns old with writes applied. Each write takes the key's
// previous version + 1, so repeated writes to one key in a block get
// consecutive versions. A delete is kept as a tombstone so the version
// survives it.
func applyWrites(old map[string]*valueVersion, writes []write) map[string]*valueVersion {
	if len(writes) == 0 {
		return old // snapshots are immutable, so sharing is safe
	}
	data := maps.Clone(old)
	for _, w := range writes {
		var version uint64
		if prev, ok := data[w.key]; ok {
			version = prev.version + 1
		}
		data[w.key] = &valueVersion{
			value:    w.value,
			blockNum: w.blockNum,
			txNum:    w.txNum,
			version:  version,
			txID:     w.txID,
			isDelete: w.isDelete,
		}
	}
	return data
}

// verifyReplay checks a redelivered tip block against the current snapshot.
// Only the last write per key is stored, so only that is compared.
func verifyReplay(cur *snapshot, writes []write) error {
	final := make(map[string]write, len(writes))
	for _, w := range writes {
		final[w.key] = w
	}
	for key, w := range final {
		stored, ok := cur.data[key]
		switch {
		case !ok:
			return fmt.Errorf("conflicting write for %q at block=%d: nothing stored for this key, replayed is %s", key, w.blockNum, kind(w.isDelete))
		case stored.isDelete != w.isDelete:
			return fmt.Errorf("conflicting write for %q at block=%d: stored is %s, replayed is %s", key, w.blockNum, kind(stored.isDelete), kind(w.isDelete))
		case stored.txID != w.txID:
			return fmt.Errorf("conflicting write for %q at block=%d: stored by tx %q, replayed by tx %q", key, w.blockNum, stored.txID, w.txID)
		case !w.isDelete && !bytes.Equal(stored.value, w.value):
			return fmt.Errorf("conflicting write for %q at block=%d: stored value (%d bytes) differs from replayed (%d bytes), both from tx %q", key, w.blockNum, len(stored.value), len(w.value), w.txID)
		}
	}
	return nil
}

func kind(isDelete bool) string {
	if isDelete {
		return "a delete"
	}
	return "a value write"
}

// RevertToBlock rewinds to the state at blockNumber: values and versions as
// they were, keys written later gone, and later history dropped. Like
// SnapshotAt, it uses the newest snapshot at or below blockNumber. Reverting
// to the tip is a no-op; reverting forward or below the window fails.
func (kvs *LightKVS) RevertToBlock(blockNumber uint64) error {
	kvs.mu.Lock()
	defer kvs.mu.Unlock()

	cur := kvs.current.Load()
	if blockNumber == cur.blockNumber {
		return nil
	}
	i := -1
	if blockNumber < cur.blockNumber {
		i = kvs.find(blockNumber)
	}
	if i < 0 {
		return fmt.Errorf("cannot revert: snapshot not found for block number %d", blockNumber)
	}

	kvs.current.Store(&snapshot{blockNumber: blockNumber, data: kvs.history[i].data})
	clear(kvs.history[i:kvs.count])
	kvs.count = i
	logger.Debugf("reverted to block %d", blockNumber)
	return nil
}

// HistorySize returns how many past blocks the store keeps.
func (kvs *LightKVS) HistorySize() int {
	return len(kvs.history)
}

// BlockNumber returns the block of the current snapshot.
func (kvs *LightKVS) BlockNumber(context.Context) (uint64, error) {
	return kvs.current.Load().blockNumber, nil
}

// Close is a no-op.
func (kvs *LightKVS) Close() error {
	return nil
}
