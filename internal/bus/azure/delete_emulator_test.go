//go:build emulator

package azure_test

import (
	"context"
	"testing"
	"time"

	"github.com/samuelstrom93/lazybus/internal/bus"
	"github.com/samuelstrom93/lazybus/internal/bus/azure"
	"github.com/samuelstrom93/lazybus/internal/seed"
)

func TestEmulatorDelete(t *testing.T) {
	amqpPort := port(t, "LAZYBUS_EMULATOR_AMQP_PORT", 5682)
	adminPort := port(t, "LAZYBUS_EMULATOR_ADMIN_PORT", 5310)
	cs := azure.EmulatorConnectionString("localhost", amqpPort)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := seed.Run(ctx, seed.Config{ConnectionString: cs, AdminPort: adminPort, Reset: true}); err != nil {
		t.Fatal(err)
	}
	b := azure.New()
	defer b.Close(context.Background())
	ns, err := b.AddConnectionString(cs, adminPort)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("queue", func(t *testing.T) {
		checkDeleteUI(t, b, ns, bus.Entity{Path: seed.Queue, Kind: bus.KindQueue}, seed.QueueMessages())
	})
	t.Run("subscription", func(t *testing.T) {
		ent := bus.Entity{Path: seed.Topic + "/" + seed.Subscription, Kind: bus.KindSubscription}
		checkDeleteUI(t, b, ns, ent, seed.SubscriptionMessages())
	})
}
