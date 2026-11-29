package recoverybundle

// CleanObject returns a deep copy of a Kubernetes object without the fields
// the API server owns and a restore must not send back: uid, resourceVersion,
// generation, creationTimestamp, managedFields and selfLink are reassigned on
// create; ownerReferences point at a uid that will not exist in the new
// cluster, so keeping them would let the garbage collector delete the object.
// The last-applied annotation is client bookkeeping that would go stale.
// status is kept only when keepStatus is set, for kinds whose status carries
// information a human needs (reference objects), never for objects applied.
func CleanObject(obj map[string]any, keepStatus bool) map[string]any {
	out := deepCopyMap(obj)
	if !keepStatus {
		delete(out, "status")
	}
	meta, ok := out["metadata"].(map[string]any)
	if !ok {
		return out
	}
	for _, k := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields", "selfLink", "ownerReferences"} {
		delete(meta, k)
	}
	if ann, ok := meta["annotations"].(map[string]any); ok {
		delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
		if len(ann) == 0 {
			delete(meta, "annotations")
		}
	}
	return out
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopy(v)
	}
	return out
}

// deepCopy copies what a JSON-decoded tree holds: maps, []any and scalars
// (strings, bools, json.Number, nil). Every object this package copies was
// decoded from JSON, and so holds nothing else; a typed slice or map, which no
// decoder makes, would be shared rather than copied.
func deepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return deepCopyMap(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = deepCopy(e)
		}
		return out
	default:
		return v
	}
}
