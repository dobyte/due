//go:build integration
// +build integration

// These tests require a running Nacos server (defaulting to http://127.0.0.1:8848/nacos) and are
// excluded from the default test run. Run them with:
//
//	go test -tags integration ./...
package nacos_test

import (
	"context"
	"testing"
	"time"

	"github.com/dobyte/due/config/nacos/v2"
	"github.com/dobyte/due/v2/config"
)

func init() {
	source := nacos.NewSource(
		nacos.WithFiles("*"),
		nacos.WithUsername("nacos"),
		nacos.WithPassword("nacos"),
		nacos.WithMode(config.ReadWrite),
	)
	config.SetConfigurator(config.NewConfigurator(config.WithSources(source)))
}

func TestWatch(t *testing.T) {
	ticker1 := time.NewTicker(2 * time.Second)
	ticker2 := time.After(time.Minute)

	for {
		select {
		case <-ticker1.C:
			t.Log(config.Get("config.timezone").String())
			t.Log(config.Get("config.pid").String())
		case <-ticker2:
			config.Close()
			return
		}
	}
}

func TestLoad(t *testing.T) {
	// ctx := context.Background()
	// file := "config.json"
	// c, err := config.Load(ctx, nacos.Name, file)
	// if err != nil {
	// 	t.Fatal(err)
	// }

	// t.Log(c[0].Name)
	// t.Log(c[0].Path)
	// t.Log(c[0].Format)
	// t.Log(c[0].Content)
	// t.Log(string(c[0].Content))

	t.Log(config.Get("config.timezone").String())
	t.Log(config.Get("config.pid").String())
}

func TestStore(t *testing.T) {
	ctx := context.Background()
	file := "config.json"
	content1 := map[string]any{
		"timezone": "Local",
	}

	content2 := map[string]any{
		"timezone": "UTC",
		"pid":      "./run/gate.pid",
	}

	err := config.Store(ctx, nacos.Name, file, content1, true)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Second)

	err = config.Store(ctx, nacos.Name, file, content2)
	if err != nil {
		t.Fatal(err)
	}
}

func BenchmarkGet(b *testing.B) {
	for b.Loop() {
		config.Get("config").Value()
	}
}
