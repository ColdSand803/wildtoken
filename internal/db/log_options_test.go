package db

import (
	"context"
	"fmt"
	"testing"
)

func TestRecentLogOptionsAreDistinctAndBounded(t *testing.T) {
	database := memoryDB(t)
	for id := 1; id <= 110; id++ {
		if _, err := database.Exec(`INSERT INTO request_logs
            (id, created_at, method, path, upstream_name, downstream_token_name,
             model, request_model, upstream_model, client_ip)
            VALUES (?, datetime('now', ?), 'POST', '/v1', ?, ?, ?, ?, ?, ?)`,
			id, fmt.Sprintf("-%d minutes", 110-id), " channel ", " token ",
			fmt.Sprintf("model-%03d", id), " shared-model ", " upstream-model ", " 192.0.2.1 "); err != nil {
			t.Fatal(err)
		}
	}

	options, err := RecentLogOptions(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	if len(options.UpstreamNames) != 1 || options.UpstreamNames[0] != "channel" {
		t.Errorf("channel names = %v", options.UpstreamNames)
	}
	if len(options.TokenNames) != 1 || options.TokenNames[0] != "token" {
		t.Errorf("token names = %v", options.TokenNames)
	}
	if len(options.Models) != 100 {
		t.Fatalf("models = %d, want 100 distinct choices", len(options.Models))
	}
	if options.Models[0] != "shared-model" || options.Models[1] != "upstream-model" ||
		options.Models[2] != "model-110" || options.Models[99] != "model-013" {
		t.Errorf("models do not follow recent rows: %v", options.Models)
	}
	if len(options.ClientIPs) != 1 || options.ClientIPs[0] != "192.0.2.1" {
		t.Errorf("client IPs = %v", options.ClientIPs)
	}
}

func TestRecentLogOptionsEmptyDatabaseUsesEmptyArrays(t *testing.T) {
	options, err := RecentLogOptions(context.Background(), memoryDB(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, values := range [][]string{options.UpstreamNames, options.TokenNames, options.Models, options.ClientIPs} {
		if values == nil || len(values) != 0 {
			t.Fatalf("empty options must encode as [], got %#v", values)
		}
	}
}

func TestRecentLogOptionsHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := RecentLogOptions(ctx, memoryDB(t)); err == nil {
		t.Fatal("cancelled options query completed successfully")
	}
}
