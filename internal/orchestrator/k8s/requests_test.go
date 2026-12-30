package k8s

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/codeblocktz/yacht/internal/orchestrator"
)

// atServer is an orchestrator whose API server is a test's.
func atServer(t *testing.T, h http.HandlerFunc) *Orchestrator {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return NewWithClient(client, slog.New(slog.DiscardHandler))
}

// A Traefik pod that takes the connection and never answers costs one read.
// The sleeper asks from its loop, whose context never ends: unbounded, no app
// would be put to sleep, or found abandoned mid-wake, until a restart.
func TestARequestCountThatNeverComesIsGivenUpOn(t *testing.T) {
	old := metricsTimeout
	metricsTimeout = 100 * time.Millisecond
	t.Cleanup(func() { metricsTimeout = old })
	asked := make(chan struct{}, 1)
	o := atServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/proxy") {
			asked <- struct{}{}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"kind":"PodList","apiVersion":"v1","items":[
			{"metadata":{"name":"traefik-1","namespace":"kube-system"},"status":{"phase":"Running"}}]}`)
	})
	// Far longer than the read may take, and only so that a failure ends.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := o.RequestCounts(ctx, []orchestrator.Ref{{Owner: "o", Namespace: "n", Name: "a"}})
	if len(asked) != 1 {
		t.Fatalf("Traefik was not asked: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Errorf("RequestCounts = %v, with the caller's own context %v; want it given up on first", err, ctx.Err())
	}
}
