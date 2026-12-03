package tools

import (
	"context"
	"fmt"
	"path/filepath"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	permission "github.com/znasllc-io/memql/core/computerpermission"
)

// The machine independently derives the effect from the actual wire arguments.
// It keeps its own consent, filesystem restrictions, shell policy, process
// limits and working-directory binding even when the server has a signed plan.
func (d *Dispatcher) dispatchGoalMachinePermission(ctx context.Context, dispatch *memqlv1.ToolDispatch, args map[string]any) (*memqlv1.Success, *memqlv1.Failure) {
	c := dispatch.GetComputerPermission()
	root := ""
	if c.GetKind() == permission.GoalReadDirectory {
		root = c.GetDirectory()
	}
	s, _, _, err := permission.GoalOperation(permission.Request{Tool: dispatch.GetTool(), Action: dispatch.GetAction(), Args: args}, root)
	if err != nil || s.Kind != c.GetKind() || s.Directory != c.GetDirectory() {
		return nil, failure("computer_permission_refused", "This call does not match the action and path in the reviewed goal.")
	}
	if err := permissionLocalPath(d.policy, s.Directory); err != nil {
		return nil, failure("fs_denied", err.Error())
	}
	if s.Kind == permission.GoalRead || s.Kind == permission.GoalReadDirectory {
		if dec := d.consent.AllowsDirectoryRead(s.Action); !dec.Allowed {
			return nil, failure("consent_required", dec.Reason)
		}
		return runScopedRead(ctx, s.Action, argString(args, "path"), args, d.policy)
	}
	if dec := d.consent.Allows(s.Tool, s.Action); !dec.Allowed {
		return nil, failure("consent_required", dec.Reason)
	}
	if err := ctx.Err(); err != nil {
		return nil, failure("cancelled", err.Error())
	}
	if s.Kind == permission.GoalWrite {
		content := argString(args, "content")
		if err := writeReviewedFile(s.Directory, []byte(content)); err != nil {
			return nil, failure("fs_failed", fmt.Sprintf("Could not write the reviewed file: %v", err))
		}
		return successJSON(map[string]any{"path": s.Directory, "bytes": len(content)}, 0, len(content), 0, ""), nil
	}
	if err := permissionLocalPath(d.policy, s.CWD); err != nil {
		return nil, failure("fs_denied", err.Error())
	}
	dir, err := openPermissionPath(s.CWD, true)
	if err != nil {
		return nil, failure("computer_permission_refused", "The exact reviewed working directory must be reachable without links.")
	}
	defer dir.Close()
	if s.Kind == permission.GoalRemove && filepath.Dir(s.Directory) != s.CWD {
		return nil, failure("computer_permission_refused", "The reviewed file must belong to the exact working directory.")
	}
	return runExecWithDirectory(ctx, args, d.policy, dir)
}
