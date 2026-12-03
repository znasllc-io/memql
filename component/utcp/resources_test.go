package utcp

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

type fakeResourceEngine struct {
	resources    []map[string]any
	prompts      []map[string]any
	readText     string
	getText      string
	onUpdate     func() // captured from subscribe
	unsubscribed bool
}

func (f *fakeResourceEngine) UTCPConceptResources() []map[string]any { return f.resources }
func (f *fakeResourceEngine) UTCPReadConceptResource(ctx context.Context, uri string) (string, error) {
	return f.readText, nil
}
func (f *fakeResourceEngine) UTCPSubscribeConceptResource(uri string, onUpdate func()) (func(), error) {
	f.onUpdate = onUpdate
	return func() { f.unsubscribed = true }, nil
}
func (f *fakeResourceEngine) UTCPPromptDefinitions() []map[string]any { return f.prompts }
func (f *fakeResourceEngine) UTCPGetPrompt(name string, args map[string]any) (string, error) {
	return f.getText, nil
}

func resourceServer(eng *fakeResourceEngine) *Server {
	return NewServer(slog.Default(), "test", "0", eng, Config{})
}

func TestResourceAndPromptNativeTools(t *testing.T) {
	eng := &fakeResourceEngine{resources: []map[string]any{{"uri": "memql://concept/a"}}, prompts: []map[string]any{{"name": "example"}}, readText: `{"rows":[]}`, getText: "Welcome"}
	srv := resourceServer(eng)
	for _, tc := range []struct {
		name    string
		args    map[string]any
		wantErr bool
	}{
		{"list_concept_resources", nil, false}, {"wait_for_concept_change", map[string]any{"uri": "memql://concept/a"}, false}, {"list_prompts", nil, false}, {"read_concept_resource", map[string]any{"uri": "memql://concept/a"}, false}, {"render_prompt", map[string]any{"name": "example"}, false}, {"read_concept_resource", nil, true}, {"render_prompt", nil, true},
	} {
		v, err := srv.Call(context.Background(), tc.name, tc.args)
		if (err != nil) != tc.wantErr || v == nil && err == nil {
			t.Fatalf("%s: %v %v", tc.name, v, err)
		}
	}
}

func TestConceptWatcherReturnsOnlyAVisibleRevisionAndUnsubscribes(t *testing.T) {
	eng := &fakeResourceEngine{readText: `[{"id":"mine"}]`}
	result, err := waitForConceptChange(context.Background(), eng, "memql://concept/a", "", time.Millisecond)
	if err != nil || result["changed"] != false || !eng.unsubscribed {
		t.Fatal(result, err)
	}
	previous := result["revision"].(string)
	eng.unsubscribed = false
	result, err = waitForConceptChange(context.Background(), eng, "memql://concept/a", previous, time.Millisecond)
	if err != nil || result["changed"] != false || !eng.unsubscribed {
		t.Fatal(result, err)
	}
	eng.readText = `[]`
	result, err = waitForConceptChange(context.Background(), eng, "memql://concept/a", previous, time.Millisecond)
	if err != nil || result["changed"] != true || result["revision"] == previous {
		t.Fatal(result, err)
	}
}
