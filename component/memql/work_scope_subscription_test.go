package memql

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// A stream is sent the Work of the destination ITS session signed in to, and
// the context the fan-out happens to run on has no say.
//
// auth.ContextWithAccess keeps a person's destination when their actor is
// rebuilt with none. The fan-out installs a subscriber's actor to ask the row
// gate about one event, and for a MemQL OS stream that actor names no
// destination on purpose. If the fan-out ever ran where the same person was
// acting in a deployable (the writer's own context, say), keeping that
// destination would hand the deployable's rows to their MemQL OS stream.
func TestASubscribersDestinationIsItsStreamsOwn(t *testing.T) {
	const person, studio = "v1:identity:user:subscriber", "site:studio:production"
	inStudio := []byte(`{"ownerUserId":"` + person + `","workScope":"` + studio + `"}`)
	inOS := []byte(`{"ownerUserId":"` + person + `"}`)
	ambient := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: person, Role: auth.RoleWriter, WorkScope: studio})

	osStream := &auth.AccessContext{UserId: person, Role: auth.RoleWriter}
	if got := AdmitSubscriptionRow(ambient, osStream, "v1:work:goal", "g-studio", inStudio); got != SubscriptionDeny {
		t.Fatalf("the person's MemQL OS stream was sent a deployable's goal (%s), because the fan-out ran where they were acting in that deployable", got)
	}
	if got := AdmitSubscriptionRow(ambient, osStream, "v1:work:goal", "g-os", inOS); got == SubscriptionDeny {
		t.Fatal("the person's MemQL OS stream was refused their own MemQL OS goal: the stream was read as the deployable's")
	}

	studioStream := &auth.AccessContext{UserId: person, Role: auth.RoleWriter, WorkScope: studio}
	if got := AdmitSubscriptionRow(context.Background(), studioStream, "v1:work:goal", "g-os", inOS); got != SubscriptionDeny {
		t.Fatalf("a deployable's stream was sent a MemQL OS goal (%s)", got)
	}
	if got := AdmitSubscriptionRow(context.Background(), studioStream, "v1:work:goal", "g-studio", inStudio); got == SubscriptionDeny {
		t.Fatal("a deployable's stream was refused its own goal")
	}
}
