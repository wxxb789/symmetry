package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

func newLaunchIncarnationID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("launch-%d", time.Now().UTC().UnixNano())
	}
	return "launch-" + hex.EncodeToString(raw[:])
}
