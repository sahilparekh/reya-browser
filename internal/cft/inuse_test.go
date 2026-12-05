//go:build unix

package cft

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A build a running browser holds is never pruned, in this process or another (the lock is
// on the build directory); once released it is. Hold refuses a build that is gone and does
// nothing for a browser outside the cache.
func TestPruneKeepsBuildsInUse(t *testing.T) {
	c := newCDN(t, false)
	vs := []string{"138.0.0.1", "139.0.0.1", "140.0.0.1"}
	for _, v := range vs {
		c.addRelease("", v, PlatformLinux64)
	}
	m := newManager(t, c, PlatformLinux64, func(o *Options) {
		o.probe = func(_ context.Context, exe string) (string, error) {
			return "Google Chrome for Testing " + filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(exe)))), nil
		}
	})
	paths := map[string]string{}
	for _, v := range vs {
		in, err := m.Install(context.Background(), v)
		if err != nil {
			t.Fatal(v, err)
		}
		paths[v] = in.Path
	}
	release, err := Hold(m.Dir(), paths["138.0.0.1"])
	if err != nil {
		t.Fatal(err)
	}
	// A second holder (another browser from the same build) shares it.
	release2, err := Hold(m.Dir(), paths["138.0.0.1"])
	if err != nil {
		t.Fatal(err)
	}
	removed, inUse, err := m.PruneInUse(1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{"139.0.0.1"}) || !slices.Equal(inUse, []string{"138.0.0.1"}) {
		t.Fatalf("removed %v, in use %v", removed, inUse)
	}
	if _, err := os.Stat(paths["138.0.0.1"]); err != nil {
		t.Fatalf("the build in use is gone: %v", err)
	}
	release()
	if _, inUse, _ := m.PruneInUse(1); !slices.Equal(inUse, []string{"138.0.0.1"}) {
		t.Fatalf("one holder left, in use %v", inUse)
	}
	release2()
	removed, inUse, err = m.PruneInUse(1)
	if err != nil || !slices.Equal(removed, []string{"138.0.0.1"}) || len(inUse) != 0 {
		t.Fatalf("after release: removed %v, in use %v, %v", removed, inUse, err)
	}
	if _, err := Hold(m.Dir(), paths["138.0.0.1"]); err == nil {
		t.Error("a removed build was held")
	}
	// Outside the cache, or not a build path: nothing to hold.
	for _, exe := range []string{"/usr/bin/chrome", filepath.Join(m.Dir(), "downloads", "x"), filepath.Join(m.Dir(), "..", "x", "y", "z")} {
		rel, err := Hold(m.Dir(), exe)
		if err != nil || rel == nil {
			t.Errorf("Hold(%s) = %v", exe, err)
		} else {
			rel()
		}
	}
}

// Hold waits while prune has the build locked and then fails when it was removed meanwhile.
func TestHoldWaitsForPrune(t *testing.T) {
	c := newCDN(t, false)
	c.addRelease("", "140.0.0.1", PlatformLinux64)
	m := newManager(t, c, PlatformLinux64)
	in, err := m.Install(context.Background(), "140.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	unuse, ok := tryRemoveLock(in.Dir)
	if !ok {
		t.Fatal("no exclusive lock on an unused build")
	}
	old := holdWait
	holdWait = 300 * time.Millisecond
	defer func() { holdWait = old }()
	start := time.Now()
	if _, err := Hold(m.Dir(), in.Path); err == nil || time.Since(start) < 250*time.Millisecond {
		t.Errorf("Hold during removal: %v after %s", err, time.Since(start))
	}
	unuse()
	rel, err := Hold(m.Dir(), in.Path)
	if err != nil {
		t.Fatal(err)
	}
	rel()
}
