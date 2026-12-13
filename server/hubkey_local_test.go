package main

import (
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/hubclient"
)

func TestBuiltInAdminKeyIsAValidPublicKey(t *testing.T) {
	if _, err := hubclient.ParsePublicKey(defaultHubAdminKey); err != nil {
		t.Fatalf("defaultHubAdminKey: %v", err)
	}
}
