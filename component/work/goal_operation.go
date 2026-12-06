package work

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// GoalOperationEffect is shared by template inspection and execution. Hash every
// argument, even those omitted from the human-facing description. Credentials,
// raw file contents and arbitrary document bodies never belong in a review row.
func GoalOperationEffect(operation, target string, args map[string]any) (GoalPlanEffect, error) {
	if operation == "" || target == "" {
		return GoalPlanEffect{}, fmt.Errorf("work: an operation and its target are required")
	}
	if args == nil {
		args = map[string]any{}
	}
	binding, err := GoalBinding(map[string]any{"arguments": args})
	if err != nil {
		return GoalPlanEffect{}, err
	}
	effect := GoalPlanEffect{Operation: operation, Target: target, Binding: binding}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	properties := make([]string, 0, len(keys))
	words := strings.ToLower(target)
	for _, k := range keys {
		key := strings.ToLower(k)
		switch key {
		case "operation", "action", "method":
			if v, ok := args[k].(string); ok {
				words += " " + strings.ToLower(v)
			}
		}
		show := strings.HasSuffix(key, "id") || key == "action" || key == "method" || key == "operation" || key == "path" || key == "source" || key == "destination" || key == "host" || key == "status"
		if strings.Contains(key, "credential") || strings.Contains(key, "secret") || strings.Contains(key, "token") || strings.Contains(key, "password") || strings.Contains(key, "authorization") {
			continue
		}
		v, ok := args[k].(string)
		if !show || !ok || v == "" || len(v) > 256 || strings.ContainsFunc(v, unicode.IsControl) {
			continue
		}
		properties = append(properties, k+"="+strconv.Quote(v))
	}
	for _, term := range []string{"delete", "remove", "destroy", "purge", "revoke", "overwrite", "replace", "reset", "truncate", "drop", "disable", "archive"} {
		if strings.Contains(words, term) {
			effect.Destructive = true
			break
		}
	}
	effect.Description = fmt.Sprintf("Run %s %s", operation, target)
	if len(properties) > 0 {
		effect.Description += " with " + strings.Join(properties, ", ")
	}
	if effect.Destructive {
		effect.Description += ". This operation can remove or replace existing data or access."
	}
	// Workbench file and command arguments are nested under the dispatch
	// operation. Describe their actual scope without copying scripts, content or
	// credentials into the review. The entire envelope remains hash-bound.
	if strings.HasSuffix(strings.ToLower(target), "workbenchdispatchhost") {
		inner, _ := args["args"].(map[string]any)
		path, _ := inner["path"].(string)
		if path != "" && len(path) <= 256 && !strings.ContainsFunc(path, unicode.IsControl) {
			effect.Description += ". Workbench file " + strconv.Quote(path) + "."
		}
		switch args["action"] {
		case "exec":
			effect.Destructive = true
			effect.Description += ". Runs a shell command in this goal’s Workbench. It can delete or overwrite files throughout that workspace."
		case "fs_write":
			effect.Destructive = true
			effect.Description += ". Writes the file and can replace its previous contents."
		case "workspace_recover":
			effect.Destructive = true
			effect.Description += ". Restores this goal’s workspace and can replace its current contents."
		case "http_fetch":
			describeGoalHTTP(&effect, inner)
		}
	}
	if operation == "webhook" {
		describeGoalHTTP(&effect, args)
	}
	return effect, nil
}

// Keep URL credentials, query values, request bodies and signed path segments
// out of persistent review text. The binding still pins the entire request.
func describeGoalHTTP(effect *GoalPlanEffect, args map[string]any) {
	raw, _ := args["url"].(string)
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		effect.Description += ". Request destination " + u.Host + "."
	}
	method, _ := args["method"].(string)
	switch strings.ToUpper(method) {
	case "", "GET", "HEAD", "OPTIONS":
	case "POST":
		effect.Destructive = true
		effect.Description += ". A POST may create or change remote data."
	case "PUT", "PATCH":
		effect.Destructive = true
		effect.Description += ". This request can replace or update remote data."
	case "DELETE":
		effect.Destructive = true
		effect.Description += ". This request removes remote data."
	default:
		effect.Destructive = true
		effect.Description += ". This method may change remote data."
	}
}
