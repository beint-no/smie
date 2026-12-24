package worker_test

import (
	"testing"
	"time"

	"github.com/beint-no/smie/internal/testkit"
	"github.com/beint-no/smie/internal/worker"
)

// A private worker answers on its standard output, where a tool must not write.
func TestToolsMayPrint(t *testing.T) {
	testkit.Home(t)
	t.Setenv("SMIE_NO_DAEMON", "1")
	tool, err := worker.CompileTool("print", map[string]string{"Print.java": `
		public class Print {
			public static void main(String[] args) { System.out.print("no newline"); }
		}`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool := worker.NewPool(nil, 1)
	done := make(chan error, 1)
	go func() { done <- pool.RunTool([]string{tool}, "Print") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		_ = pool.Close()
	case <-time.After(20 * time.Second):
		t.Fatal("the answer was lost")
	}
}
