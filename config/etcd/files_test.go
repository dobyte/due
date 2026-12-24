package etcd

import (
	"context"
	"testing"
	"time"

	"github.com/dobyte/due/v2/config"
	"github.com/dobyte/due/v2/errors"
)

func TestMatchFile(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		value string
		want  bool
	}{
		{name: "no files", files: nil, value: "config.json", want: false},
		{name: "all", files: []string{"*"}, value: "gateway/config.json", want: true},
		{name: "exact", files: []string{"config.json"}, value: "config.json", want: true},
		{name: "exact mismatch", files: []string{"config.json"}, value: "gate.json", want: false},
		{name: "pattern", files: []string{"gateway/*.yaml"}, value: "gateway/gate.yaml", want: true},
		{name: "pattern mismatch", files: []string{"gateway/*.yaml"}, value: "config.json", want: false},
		{name: "wildcard crosses separator", files: []string{"*.yaml"}, value: "gateway/gate.yaml", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Source{opts: &options{files: tt.files}}

			if got := s.matchFile(tt.value); got != tt.want {
				t.Fatalf("matchFile(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestStoreRejectsEmptyFile(t *testing.T) {
	s := &Source{opts: &options{mode: config.ReadWrite}}

	if err := s.Store(context.Background(), "", []byte(`{}`)); err == nil {
		t.Fatal("expect an error for the empty file name")
	}
}

// TestWatchClosedSource verifies that a closed source rejects new watchers instead of registering a
// watcher that is never stopped.
func TestWatchClosedSource(t *testing.T) {
	s := NewSource()

	if err := s.Close(); err != nil {
		t.Fatalf("close source failed, err: %v", err)
	}

	if _, err := s.Watch(context.Background()); !errors.Is(err, errors.ErrClosedConfigSource) {
		t.Fatalf("expect ErrClosedConfigSource, actual: %v", err)
	}
}

// TestClosedSourceRejectsLoadAndStore verifies that a closed source rejects Load and Store.
func TestClosedSourceRejectsLoadAndStore(t *testing.T) {
	s := NewSource()

	if err := s.Close(); err != nil {
		t.Fatalf("close source failed, err: %v", err)
	}

	if _, err := s.Load(context.Background(), "config.json"); !errors.Is(err, errors.ErrClosedConfigSource) {
		t.Fatalf("expect ErrClosedConfigSource from Load, actual: %v", err)
	}

	if err := s.Store(context.Background(), "config.json", []byte(`{}`)); !errors.Is(err, errors.ErrClosedConfigSource) {
		t.Fatalf("expect ErrClosedConfigSource from Store, actual: %v", err)
	}
}

func TestEmptyFileSelection(t *testing.T) {
	s := NewSource(WithMode(config.ReadWrite)).(*Source)
	if s.opts.client != nil {
		t.Fatal("created a client for an empty file list")
	}
	defer s.Close()
	if got, err := s.Load(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("Load() = %v, %v", got, err)
	}
	if _, err := s.Load(t.Context(), "config.json"); !errors.Is(err, errors.ErrFileNotConfigured) {
		t.Fatalf("explicit Load error = %v", err)
	}
	if err := s.Store(t.Context(), "config.json", []byte("changed")); !errors.Is(err, errors.ErrFileNotConfigured) {
		t.Fatalf("Store error = %v", err)
	}

	watchCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	w, err := s.Watch(watchCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Next(); !errors.Is(err, context.Canceled) && !errors.Is(err, errors.ErrWatcherStopped) {
		t.Fatalf("Next error = %v", err)
	}
}
