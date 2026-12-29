package server

import (
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestEffectiveCredentialsTracking(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []grpc.ServerOption
		want bool
	}{
		{"plain", nil, false},
		{"limits", []grpc.ServerOption{grpc.MaxRecvMsgSize(1024), grpc.NumStreamWorkers(1)}, false},
		{"credentials", []grpc.ServerOption{grpc.Creds(insecure.NewCredentials()), grpc.NumStreamWorkers(1)}, true},
		{"cleared", []grpc.ServerOption{grpc.Creds(insecure.NewCredentials()), grpc.Creds(nil)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewServer(&Options{Addr: "127.0.0.1:0", ServerOpts: tc.opts, ShutdownTimeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			cred, err := serverCredentials(s.server)
			if err != nil {
				t.Fatal(err)
			}
			if s.Endpoint().IsSecure() {
				t.Fatal("plaintext credentials advertised as secure")
			}
			if _, got := cred.(trackingCredentials); got != tc.want {
				t.Fatalf("connection tracker enabled=%v", got)
			}
		})
	}
}
