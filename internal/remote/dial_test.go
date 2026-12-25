package remote

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Dukotah/hv/internal/daemon"
)

// dialManager connects a Manager to the helper, retrying while the endpoint is
// between owners.
func dialManager(t *testing.T, ep daemon.Endpoint, budget time.Duration) (*daemon.Client, *Manager) {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	deadline := time.Now().Add(budget)
	var last error
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cli, err := daemon.Dial(ctx, daemon.ClientOptions{Endpoint: ep, Name: fmt.Sprintf("console-%d", attempt)})
		cancel()
		if err == nil {
			m := New(cli, Options{
				Name: "console", Logger: quiet,
				ResyncSettle: 5 * time.Millisecond, ResyncMaxWait: 100 * time.Millisecond,
			})
			return cli, m
		}
		last = err
		time.Sleep(time.Duration(10+attempt*10) * time.Millisecond)
	}
	t.Fatalf("no daemon answered on %s within %s: %v", ep, budget, last)
	return nil, nil
}
