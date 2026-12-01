package reviewspack_test

// operator_placement_db_test.go -- THE CLUSTER'S OPERATORS ARE PLACED IN THE CLIENT
// ACCOUNTS THESE TESTS SEED.
//
// Under push B an operator reaches a client's store only through the place its account
// gave them, and the boundary judges them by their STORED role. The tests below that act
// as "the cluster's operator" on a store of a client's organization are not tests of an
// operator who was not placed, so asPerson gives an operator role a stored owner-role
// row and a place in every account seeded in this test binary: here for the accounts
// seeded so far, and from seedOrganization for the ones seeded later. The membership has
// origin "creator", which the boundary counts without an approver. Rows are not removed,
// as the other seeds of this suite are not.

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/auth"
)

var operatorPlacement = &placementRegistry{placed: map[string]bool{}}

// placementWindow bounds how many recent operators and accounts the registry places
// against each other. A test uses the ones it has just made; placing every operator in
// every account of the binary grows each person's memberships with the run, and their
// every request reads them all (a full run of this suite stopped finishing).
const placementWindow = 6

type placementRegistry struct {
	mu        sync.Mutex
	operators []string
	accounts  []string
	placed    map[string]bool
}

func (r *placementRegistry) insert(id, concept string, payload map[string]any) {
	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	if _, err := liveDB.DB.ExecContext(context.Background(), `INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture',$3,'object','{}',$4,'{"kind":"system","name":"test-fixture"}')`,
		id, time.Now().UTC().Truncate(time.Microsecond), concept, string(body)); err != nil {
		panic("place an operator: " + err.Error())
	}
}

// operator registers an operator id with the role the test acts under. A person who
// already has a stored row (a merchant a test seeded, who a test then acts as under a
// hand-built context) keeps the role their row holds and is not registered: this is for
// the ids that exist only as a context.
func (r *placementRegistry) operator(user string, role auth.Role) {
	user = strings.TrimPrefix(user, "v1:identity:user:")
	r.mu.Lock()
	defer r.mu.Unlock()
	var exists bool
	if err := liveDB.DB.QueryRowContext(context.Background(), `SELECT EXISTS (SELECT 1 FROM "MemoryNodes" WHERE concept = 'v1:identity:user' AND id IN ($1,$2))`, user, "v1:identity:user:"+user).Scan(&exists); err != nil {
		panic(err)
	}
	if exists {
		return
	}
	for _, known := range r.operators {
		if known == user {
			return
		}
	}
	r.operators = append(r.operators, user)
	if len(r.operators) > placementWindow {
		r.operators = r.operators[1:]
	}
	r.insert("v1:identity:user:"+user, "v1:identity:user", map[string]any{
		"displayName": user, "primaryEmail": user + "@example.test", "role": string(role), "active": true,
	})
	for _, account := range r.accounts {
		r.place(account, user)
	}
}

func (r *placementRegistry) account(account string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accounts = append(r.accounts, account)
	if len(r.accounts) > placementWindow {
		r.accounts = r.accounts[1:]
	}
	for _, user := range r.operators {
		r.place(account, user)
	}
}

func (r *placementRegistry) place(account, user string) {
	key := account + "/" + user
	if r.placed[key] {
		return
	}
	r.placed[key] = true
	r.insert("v1:identity:groupMembership:acct-"+account+"-"+user, "v1:identity:groupMembership", map[string]any{
		"groupId": "v1:identity:group:acct-" + account, "userId": "v1:identity:user:" + user,
		"accountId": "v1:accounts:account:" + account, "ownerUserId": "", "origin": "creator", "status": "active",
		"organizationRole": string(auth.AccountDeveloper),
	})
}

// operatorFor is a cluster operator, who is not the person named: where a test has an
// operator set a store up "naming the merchant", the merchant is a seeded person of the
// client's organization and a hand-built owner-role context for them would be judged by
// the role their row holds. The operator is its own id, placed by the registry.
func operatorFor(user string) context.Context {
	return asPerson("operator-for-"+strings.TrimPrefix(user, "v1:identity:user:"), auth.RoleOwner)
}
