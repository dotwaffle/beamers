package main

import (
	_ "embed"
	"testing"
)

// embeddedProbe is a test-only embed. The embed guard must see it in the
// host inspection, which proves that the inspection covers test packages.
//
//go:embed testdata/embedded.txt
var embeddedProbe string

func TestEmbeddedProbe(t *testing.T) {
	if embeddedProbe == "" {
		t.Fatal("the test-only embed is empty")
	}
}
