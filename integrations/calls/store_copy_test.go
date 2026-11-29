package calls

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"
)

// Database tests substitute a faulty engine on a shallow copy of the store. A
// copy is still the same process's store: a resource write through it wakes a
// reader that subscribed through the original, and a run finished through it
// cancels the wakeup the original scheduled. Holding the two registries by
// value gave each copy its own lock and, once a map was created lazily, its own
// waiters and timers (and go vet's copylocks check refuses the copied lock).
func TestAStoreCopySharesItsWaitersAndTimers(t *testing.T) {
	original := NewStore(nil, nil)
	copied := *original

	changed, unsubscribe := original.resourceChanges.subscribe("resource-state")
	defer unsubscribe()
	copied.resourceChanges.notify("resource-state")
	select {
	case <-changed:
	default:
		t.Fatal("a write through a copied store did not wake the original's reader")
	}

	wakeup := &workflowWakeup{key: "request", timer: time.AfterFunc(time.Hour, func() {})}
	defer wakeup.timer.Stop()
	original.turnTimers.mu.Lock()
	original.turnTimers.entries = map[string]*workflowWakeup{"run": wakeup}
	original.turnTimers.mu.Unlock()
	copied.turnTimers.cancel("run")
	original.turnTimers.mu.Lock()
	_, scheduled := original.turnTimers.entries["run"]
	original.turnTimers.mu.Unlock()
	if scheduled {
		t.Fatal("a run finished through a copied store left the original's wakeup scheduled")
	}
}

// The registries are allocated in NewStore and nowhere else, so a Store built
// by a struct literal would carry nil ones and fail at the first resource write
// or finished run rather than where it was built.
func TestEveryStoreIsBuiltByNewStore(t *testing.T) {
	files, err := parser.ParseDir(token.NewFileSet(), ".", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var literals []string
	for _, pkg := range files {
		for name, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				if fn, ok := n.(*ast.FuncDecl); ok && fn.Name.Name == "NewStore" {
					return false
				}
				if lit, ok := n.(*ast.CompositeLit); ok {
					if id, ok := lit.Type.(*ast.Ident); ok && id.Name == "Store" {
						literals = append(literals, name)
					}
				}
				return true
			})
		}
	}
	if len(literals) > 0 {
		t.Fatalf("build a Store with NewStore, which allocates its waiters and timers; struct literals in: %s", strings.Join(literals, ", "))
	}
}
