package mcp

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/tools"
)

// A planned tool with a built part can be named in the tool filter.
func TestCheckToolsTakesBuiltPart(t *testing.T) {
	enabled, err := CheckTools(tools.Default(), "snapshot,record", "")
	if err != nil || !enabled["record"] || !enabled["snapshot"] {
		t.Fatalf("enabled %v, err %v", enabled, err)
	}
	if _, err := CheckTools(tools.Default(), "record,nope", ""); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("err %v", err)
	}
}
