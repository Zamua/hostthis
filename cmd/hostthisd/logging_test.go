package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestNewLoggerFormats(t *testing.T) {
	for _, format := range []string{"", "text"} {
		var out bytes.Buffer
		logger, err := newLogger(&out, format)
		if err != nil {
			t.Fatalf("%q: %v", format, err)
		}
		logger.Info("hello", "slug", "abcd2345")
		if got := out.String(); !strings.Contains(got, "msg=hello slug=abcd2345") {
			t.Fatalf("%q wrote %q", format, got)
		}
	}

	var out bytes.Buffer
	logger, err := newLogger(&out, "json")
	if err != nil {
		t.Fatal(err)
	}
	logger.Warn("hello", "slug", "abcd2345")
	var got struct{ Time, Level, Msg, Slug string }
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %q", out.String())
	}
	if got.Level != "WARN" || got.Msg != "hello" || got.Slug != "abcd2345" {
		t.Fatalf("record %+v", got)
	}
	at, err := time.Parse(time.RFC3339Nano, got.Time)
	if err != nil || !strings.HasSuffix(got.Time, "Z") || time.Since(at) > time.Minute {
		t.Fatalf("time %q is not now in UTC", got.Time)
	}

	if _, err := newLogger(&out, "yaml"); err == nil {
		t.Fatal("an unknown format was accepted")
	}
}
