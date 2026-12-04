package apps

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/znasllc-io/memql/cockpit/internal/worker/harness"
	"github.com/znasllc-io/memql/cockpit/internal/worker/kimi"
)

// Kimi's local usage service refreshes the owner's managed OAuth credential
// and reports subscription windows without starting a model turn.
func checkKimi(ctx context.Context, spec harness.CheckSpec) harness.ReadinessSignal {
	home, err := os.UserHomeDir()
	if err != nil {
		return kimiUnknown("Kimi Code's home could not be resolved")
	}
	cfg, err := kimi.Load(kimi.Home(home), kimi.ProAlias)
	if err != nil {
		return kimiUnknown(err.Error())
	}
	if _, err := os.Stat(cfg.CredentialPath()); os.IsNotExist(err) {
		return harness.ReadinessSignal{State: harness.ReadinessSignedOut, Detail: "Kimi Code has no managed OAuth login"}
	}
	root := filepath.Join(spec.Dir, "kimi")
	if err := os.Mkdir(root, 0700); err != nil {
		return kimiUnknown("Kimi Code's private check directory could not be created")
	}
	if err := cfg.Prepare(root, "low"); err != nil {
		return kimiUnknown("Kimi Code's managed check configuration could not be prepared")
	}
	args := []string{spec.Binary, "web", "--json", "--host", "127.0.0.1", "--port", "0"}
	proc, err := spec.Launch(ctx, spec.Dir, args, kimi.Env(spec.Dir, root, "low"), false)
	if err != nil {
		return kimiUnknown("Kimi Code's usage service could not start")
	}
	stopWatch := context.AfterFunc(ctx, proc.Terminate)
	defer func() {
		stopWatch()
		proc.Terminate()
		_ = proc.Wait()
	}()
	go io.Copy(io.Discard, proc.Stderr())
	var hello struct {
		Origin string
		Token  string
	}
	if json.NewDecoder(io.LimitReader(proc.Stdout(), 8192)).Decode(&hello) != nil {
		return kimiUnknown("Kimi Code did not return a usage service address")
	}
	return kimiLocalUsage(ctx, hello.Origin, hello.Token)
}

func kimiUnknown(detail string) harness.ReadinessSignal {
	return harness.ReadinessSignal{State: harness.ReadinessUnknown, Detail: detail}
}

func kimiLocalUsage(ctx context.Context, origin, token string) harness.ReadinessSignal {
	// The token is only for this ephemeral server. Never send it to another
	// host, through a proxy or on a redirect.
	address, err := url.Parse(origin)
	if err != nil || address.Scheme != "http" || address.Hostname() != "127.0.0.1" || address.Port() == "" ||
		address.User != nil || address.Path != "" || address.RawQuery != "" || address.Fragment != "" || token == "" {
		return kimiUnknown("Kimi Code returned an invalid local usage service address")
	}
	address.Path = "/api/v1/oauth/usage"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return kimiUnknown("Kimi Code's usage request could not be created")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return kimiUnknown("Kimi Code's usage service did not respond")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return kimiUnknown("Kimi Code's local usage request failed")
	}
	return kimiPlanUsage(io.LimitReader(resp.Body, 64<<10))
}

func kimiPlanUsage(body io.Reader) harness.ReadinessSignal {
	var reply struct {
		Code *int
		Data struct {
			Kind    string
			Status  int
			Message string
			Quota   struct {
				Usages map[string]struct {
					UsedRatio *float64
					ResetAt   string
				}
			}
		}
	}
	if err := json.NewDecoder(body).Decode(&reply); err != nil || reply.Code == nil || *reply.Code != 0 {
		return kimiUnknown("Kimi Code returned an unreadable usage report")
	}
	if reply.Data.Kind != "ok" {
		if reply.Data.Kind == "error" && (reply.Data.Status == 401 || reply.Data.Message == "No token for \"kimi-code\". Run /login to authenticate.") {
			return harness.ReadinessSignal{State: harness.ReadinessSignedOut, Detail: "Kimi Code could not authenticate the managed subscription"}
		}
		return kimiUnknown("Kimi Code could not verify the subscription limits")
	}
	var resetsAt time.Time
	known, exhausted := false, false
	for _, name := range []string{"limit5h", "limit7d", "monthCode", "monthTotal"} {
		window, ok := reply.Data.Quota.Usages[name]
		if !ok {
			continue
		}
		if window.UsedRatio == nil || *window.UsedRatio < 0 {
			return kimiUnknown("Kimi Code returned an invalid subscription limit")
		}
		known = true
		if *window.UsedRatio >= 1 {
			exhausted = true
			reset, _ := time.Parse(time.RFC3339, window.ResetAt)
			if reset.After(resetsAt) {
				resetsAt = reset
			}
		}
	}
	if exhausted {
		return harness.ReadinessSignal{State: harness.ReadinessOutOfUsage, ResetsAt: resetsAt, Detail: "Kimi Code's subscription limit has been reached"}
	}
	if !known {
		return kimiUnknown("Kimi Code did not report a subscription limit")
	}
	return harness.ReadinessSignal{State: harness.ReadinessReady}
}
