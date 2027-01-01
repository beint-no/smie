package worker_test

import (
	"sync"
	"testing"
	"time"

	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/worker"
)

// When the shared worker is stopped, every request that waits for it is sent once more to a new one.
func TestRequestsSurviveAStoppedWorker(t *testing.T) {
	testkit.Home(t)
	tool, err := worker.CompileTool("sleep", map[string]string{"Sleep.java": `
		public class Sleep {
			public static void main(String[] args) throws Exception { Thread.sleep(Long.parseLong(args[0])); }
		}`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool := worker.NewPool(nil, 8)
	defer pool.Close()
	for round := range 2 {
		if err := pool.RunTool([]string{tool}, "Sleep", "0"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for i := range 40 {
			wg.Go(func() {
				if err := pool.RunTool([]string{tool}, "Sleep", "300"); err != nil {
					t.Errorf("round %d, request %d: %v", round, i, err)
				}
			})
		}
		time.Sleep(100 * time.Millisecond)
		worker.StopAll()
		wg.Wait()
	}
}
