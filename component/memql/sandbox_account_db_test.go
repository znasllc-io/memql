package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSandboxAccessIsGivenByTheDeployablesAccount(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "primary-web", "adm", "self")
	seedSiteFor(t, e, "client-web", "dev", "client")
	seedSiteFor(t, e, "other-web", "client-owner", "third")
	for _, tc := range []struct {
		site, user string
		want       bool
	}{
		{"primary-web", "primary-owner", true}, {"primary-web", "dev", true}, {"primary-web", "adm", false},
		{"client-web", "client-owner", true}, {"client-web", "primary-owner", true},
		{"client-web", "dev", false}, {"client-web", "own2", false}, {"client-web", "member", false},
		{"other-web", "primary-owner", false}, {"other-web", "client-owner", true}, {"other-web", "", false},
	} {
		t.Run(tc.site+"/"+tc.user, func(t *testing.T) {
			require.Equal(t, tc.want, e.SiteSandboxMember(context.Background(), tc.site, tc.user))
		})
	}
}
