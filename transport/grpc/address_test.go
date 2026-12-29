package grpc_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	due "github.com/dobyte/due/transport/grpc/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
)

func TestBuiltInTargetAliases(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	var (
		observer = &rpcObserver{}
		d        = &healthDiscovery{mockDiscovery: &mockDiscovery{watcher: newMockWatcher()}, addr: s.Addr()}
		tr       = due.NewTransporter(due.WithClientDiscovery(d), due.WithClientDialOptions(grpc.WithStatsHandler(observer)))
		targets  = []string{"direct://" + s.Addr(), "direct://one", "discovery://health"}
	)
	defer tr.Close()
	for _, base := range targets {
		var (
			cc       *grpc.ClientConn
			wg       sync.WaitGroup
			channels [16]*grpc.ClientConn
		)
		for i := range channels {
			wg.Go(func() {
				c, err := tr.NewClient(fmt.Sprintf("%s/?version=%d#%d", base, i, i))
				if err != nil {
					t.Error(err)
					return
				}
				channels[i] = c.Client().(*grpc.ClientConn)
			})
		}
		wg.Wait()
		cc = connection(t, tr, base)
		for _, alias := range channels {
			if cc != alias {
				t.Fatalf("%s aliases did not share a connection", base)
			}
		}
		if err := checkHealth(t, cc); err != nil {
			t.Fatal(err)
		}
		if err := checkHealth(t, connection(t, tr, base+"#other")); err != nil {
			t.Fatal(err)
		}
	}
	if got := observer.connections.Load(); got != int32(len(targets)) {
		t.Fatalf("got %d connections for %d targets", got, len(targets))
	}
}

func TestNativeResolverKeepsTarget(t *testing.T) {
	for _, scheme := range []string{"direct", "discovery"} {
		var (
			r    = manual.NewBuilderWithScheme(scheme)
			tr   = due.NewTransporter(due.WithClientDiscovery(&mockDiscovery{watcher: newMockWatcher()}), due.WithClientDialOptions(grpc.WithResolvers(r)))
			base = scheme + "://one"
			a    = connection(t, tr, base+"?region=east")
			b    = connection(t, tr, base+"?region=west")
		)
		if a == b || a.Target() != base+"?region=east" || b.Target() != base+"?region=west" {
			t.Fatal("native resolver lost query parameters")
		}
		if scheme == "direct" {
			const numeric = "direct://127.0.0.1:8011"
			if connection(t, tr, numeric) == connection(t, tr, numeric+"?v=1") {
				t.Fatal("native IPv4 query was stripped")
			}
		}
		connection(t, tr, scheme+":opaque")
		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBuiltInAuthority(t *testing.T) {
	got := make(chan string, 1)
	s, _ := healthServer(t, health.NewServer(), due.WithServerOptions(grpc.ChainUnaryInterceptor(
		func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			fields := metadata.ValueFromIncomingContext(ctx, ":authority")
			if len(fields) != 1 {
				t.Errorf("authority=%q", fields)
				got <- ""
			} else {
				got <- fields[0]
			}
			return next(ctx, req)
		})))
	for _, authority := range []string{"", "override.example"} {
		var (
			d  = &healthDiscovery{mockDiscovery: &mockDiscovery{watcher: newMockWatcher()}, addr: s.Addr()}
			tr = due.NewTransporter(due.WithClientDiscovery(d), due.WithClientDialOptions(grpc.WithAuthority(authority)))
		)
		for target, want := range map[string]string{"direct://" + s.Addr(): s.Addr(), "direct://one": "one", "discovery://health": "health"} {
			if authority != "" {
				want = authority
			}
			if err := checkHealth(t, connection(t, tr, target)); err != nil {
				t.Fatal(err)
			}
			if value := <-got; value != want {
				t.Errorf("target=%q authority=%q want=%q", target, value, want)
			}
		}
		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeTLSEndpointAndHandshake(t *testing.T) {
	var (
		fixture = httptest.NewTLSServer(nil)
		roots   = x509.NewCertPool()
	)
	defer fixture.Close()
	roots.AddCert(fixture.Certificate())
	for _, timeout := range []time.Duration{0, time.Second} {
		s, tr := healthServer(t, health.NewServer(),
			due.WithServerShutdownTimeout(timeout),
			due.WithServerOptions(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: fixture.TLS.Certificates}))),
			due.WithClientDialOptions(grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots}))),
		)
		if !s.Endpoint().IsSecure() {
			t.Errorf("TLS endpoint advertised as %s", s.Endpoint())
		}
		if err := checkHealth(t, connection(t, tr, "direct://"+s.Addr())); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResolverMetadataSafety(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	for _, mode := range []due.Dispatch{due.RoundRobin, due.Random, due.WeightedRoundRobin, due.ConsistentHash} {
		t.Run(string(mode), func(t *testing.T) {
			var (
				r     = manual.NewBuilderWithScheme("manual")
				tr    = due.NewTransporter(due.WithClientDispatch(mode), due.WithClientDialOptions(grpc.WithResolvers(r), grpc.WithNoProxy()))
				md    = metadata.Pairs("region", "west")
				state = func(value any) resolver.State {
					return resolver.State{Addresses: []resolver.Address{{Addr: s.Addr(), Metadata: value}}}
				}
				initial = state((*metadata.MD)(nil))
				cc      = connection(t, tr, "manual:///health")
			)
			defer tr.Close()
			r.InitialState(initial)
			if err := checkHealth(t, cc); err != nil {
				t.Fatal(err)
			}
			if initial.Addresses[0].Metadata == nil {
				t.Fatal("modified caller's snapshot")
			}
			for _, value := range []any{md, md, []int{1}, &md, (*metadata.MD)(nil)} {
				r.UpdateState(state(value))
				if err := checkHealth(t, cc); err != nil {
					t.Fatalf("metadata %T: %v", value, err)
				}
			}
		})
	}
}
