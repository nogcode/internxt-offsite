// Package examples_test checks that the example config loads as shipped.
package examples_test

import (
	"testing"

	"github.com/NGarate/internxt-offsite/internal/config"
)

func TestExampleConfigLoads(t *testing.T) {
	if _, err := config.Load("config.example.toml"); err != nil {
		t.Fatal(err)
	}
}
