package worker

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cuipeiyu/dockroll/internal/store"
)

func TestWorkerRunsSeriallyFIFO(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateTask("t1", "nginx-apply", "p1"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask("t2", "deploy", "p2"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []string
	active := 0
	maxActive := 0
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := New(st, map[string]Handler{
		"nginx-apply": func(ctx context.Context, task *store.Task) (string, error) {
			mu.Lock()
			active++
			if active > maxActive {
				maxActive = active
			}
			order = append(order, task.Kind+":"+task.Payload)
			mu.Unlock()
			time.Sleep(30 * time.Millisecond)
			mu.Lock()
			active--
			mu.Unlock()
			return "applied", nil
		},
		"deploy": func(ctx context.Context, task *store.Task) (string, error) {
			mu.Lock()
			active++
			if active > maxActive {
				maxActive = active
			}
			order = append(order, task.Kind+":"+task.Payload)
			mu.Unlock()
			time.Sleep(30 * time.Millisecond)
			mu.Lock()
			active--
			mu.Unlock()
			return "deployed", nil
		},
	}, log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	w.Notify()
	deadline := time.Now().Add(2 * time.Second)
	for {
		a, _ := st.GetTask("t1")
		b, _ := st.GetTask("t2")
		if a != nil && b != nil && a.Status == "succeeded" && b.Status == "succeeded" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tasks did not finish: %+v %+v", a, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if maxActive != 1 {
		t.Fatalf("max concurrency = %d, want 1", maxActive)
	}
	if len(order) != 2 || order[0] != "nginx-apply:p1" || order[1] != "deploy:p2" {
		t.Fatalf("order = %v", order)
	}
}
