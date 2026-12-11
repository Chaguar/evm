/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package app

import (
	"testing"

	"github.com/hyperledger/fabric-x-evm/common"
)

func TestGatewaySignerFromConfig_UnsetReturnsNil(t *testing.T) {
	s, err := GatewaySignerFromConfig(common.IdentityConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s != nil {
		t.Fatal("expected nil signer when identity is unset")
	}
}

func TestGatewaySignerFromConfig_FullAndHash(t *testing.T) {
	dir := testMSPDir(t)
	id := common.IdentityConfig{MspID: "Org1MSP", MSPDir: dir, Serialization: "full"}
	full, err := GatewaySignerFromConfig(id)
	if err != nil {
		t.Fatalf("full: %v", err)
	}
	fullBytes, err := full.Serialize()
	if err != nil || len(fullBytes) == 0 {
		t.Fatalf("full serialize: %v len=%d", err, len(fullBytes))
	}

	id.Serialization = "hash"
	hashed, err := GatewaySignerFromConfig(id)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	hashBytes, err := hashed.Serialize()
	if err != nil || len(hashBytes) == 0 {
		t.Fatalf("hash serialize: %v len=%d", err, len(hashBytes))
	}
	if len(hashBytes) >= len(fullBytes) {
		t.Fatalf("hash creator should be smaller than full: hash=%d full=%d", len(hashBytes), len(fullBytes))
	}
}
