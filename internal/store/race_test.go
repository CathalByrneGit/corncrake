package store

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

// Many identical and conflicting requests at once: exactly one may win.
func TestConcurrentCreate(t *testing.T) {
	driver, dsn := "memory", ""
	if u := os.Getenv("TEST_DATABASE_URL"); u != "" {
		driver, dsn = os.Getenv("TEST_DB_DRIVER"), u
	}
	s, err := Open(context.Background(), driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id := fmt.Sprint(time.Now().UnixNano())
	var mu sync.Mutex
	var wg sync.WaitGroup
	created, repeats, conflicts := 0, 0, 0
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := &Record{Summary: Summary{TenantID: "t", SubmissionID: id, ReceivedAt: time.Now().UTC()}, HoldingNumber: "h", Body: []byte(`{}`), Hash: fmt.Sprint(i % 2)}
			_, ok, err := s.Create(context.Background(), r)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case ok:
				created++
			case err == nil:
				repeats++
			case err == ErrConflict:
				conflicts++
			default:
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if created != 1 || repeats != 19 || conflicts != 20 {
		t.Errorf("created %d, repeats %d, conflicts %d", created, repeats, conflicts)
	}
}

// Several servers may start at once on an empty database.
func TestConcurrentStart(t *testing.T) {
	u := os.Getenv("TEST_DATABASE_URL")
	if u == "" {
		t.Skip("needs a database")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(context.Background(), os.Getenv("TEST_DB_DRIVER"), u)
			if err != nil {
				t.Error(err)
				return
			}
			s.Close()
		}()
	}
	wg.Wait()
}
