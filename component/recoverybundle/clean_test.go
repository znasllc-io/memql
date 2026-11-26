package recoverybundle

import (
	"reflect"
	"testing"
)

func sample() map[string]any {
	return map[string]any{
		"kind": "Deployment",
		"metadata": map[string]any{
			"name": "x", "uid": "u", "resourceVersion": "1", "generation": 3,
			"creationTimestamp": "t", "managedFields": []any{map[string]any{"a": 1}},
			"selfLink": "s", "ownerReferences": []any{map[string]any{"uid": "o"}},
			"annotations": map[string]any{
				"kubectl.kubernetes.io/last-applied-configuration": "{}",
				"keep": "me",
			},
		},
		"spec":   map[string]any{"replicas": 2, "list": []any{"a"}},
		"status": map[string]any{"ready": true},
	}
}

func TestCleanObjectStripsServerFields(t *testing.T) {
	in := sample()
	out := CleanObject(in, false)
	meta := out["metadata"].(map[string]any)
	for _, k := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields", "selfLink", "ownerReferences"} {
		if _, ok := meta[k]; ok {
			t.Fatalf("%s kept", k)
		}
	}
	if _, ok := out["status"]; ok {
		t.Fatal("status kept")
	}
	ann := meta["annotations"].(map[string]any)
	if _, ok := ann["kubectl.kubernetes.io/last-applied-configuration"]; ok || ann["keep"] != "me" {
		t.Fatal("annotations wrong")
	}
	if !reflect.DeepEqual(out["spec"], sample()["spec"]) {
		t.Fatal("spec changed")
	}
	if !reflect.DeepEqual(in, sample()) {
		t.Fatal("input mutated")
	}
	if _, ok := CleanObject(in, true)["status"]; !ok {
		t.Fatal("status dropped with keepStatus")
	}
}

func TestCleanObjectDropsEmptyAnnotations(t *testing.T) {
	in := map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		"kubectl.kubernetes.io/last-applied-configuration": "{}"}}}
	if _, ok := CleanObject(in, false)["metadata"].(map[string]any)["annotations"]; ok {
		t.Fatal("empty annotations kept")
	}
}
