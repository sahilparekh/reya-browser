package config

import (
	"strings"
	"testing"
	"time"
)

// walls.on_detect is notice unless set; pause and its spellings load; anything else is refused
// with the key named.
func TestWallsOnDetect(t *testing.T) {
	d := testDirs(t)
	if c := Default(d); c.Walls.OnDetect != "notice" {
		t.Errorf("default = %q", c.Walls.OnDetect)
	}
	writeConfig(t, d, "[walls]\non_detect = \" Pause \"\n")
	l, err := Load(Options{Dirs: d, Getenv: envMap(nil)})
	if err != nil || l.Config.Walls.OnDetect != "pause" {
		t.Fatalf("file: %+v %v", l, err)
	}
	writeConfig(t, d, "")
	l, err = Load(Options{Dirs: d, Getenv: envMap(map[string]string{"REYA_BROWSER_WALLS_ON_DETECT": "pause"})})
	if err != nil || l.Config.Walls.OnDetect != "pause" {
		t.Fatalf("environment: %v", err)
	}
	_, err = Load(Options{Dirs: d, Getenv: envMap(nil), Flags: []Flag{{Key: "walls.on_detect", Value: "solve"}}})
	if err == nil || !strings.Contains(err.Error(), "walls.on_detect") || !strings.Contains(err.Error(), "notice, pause") {
		t.Errorf("solve: %v", err)
	}
}

func TestHITLKeys(t *testing.T) {
	c := Default(testDirs(t))
	if !c.HITL.LoginPrivate || c.HITL.MaxPause.Std() != 2*time.Hour {
		t.Errorf("defaults: %+v", c.HITL)
	}
	for _, d := range []time.Duration{0, time.Minute, 48 * time.Hour} {
		c.HITL.MaxPause = Duration(d)
		if err := c.Validate(); err != nil {
			t.Errorf("max_pause %s: %v", d, err)
		}
	}
	for _, d := range []time.Duration{time.Second, -time.Minute, 200 * time.Hour} {
		c.HITL.MaxPause = Duration(d)
		if err := c.Validate(); err == nil {
			t.Errorf("max_pause %s was accepted", d)
		}
	}
}

func TestDeprecatedPauseOnCaptchaWarns(t *testing.T) {
	d := testDirs(t)
	writeConfig(t, d, "[policy]\npause_on_captcha = true\n")
	l, err := Load(Options{Dirs: d, Getenv: envMap(nil)})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, w := range l.Warnings {
		if strings.Contains(w, "pause_on_captcha") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("warnings = %q", l.Warnings)
	}
}
