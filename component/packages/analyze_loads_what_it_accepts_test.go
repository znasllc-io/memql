package packages

import (
	"testing"
)

// WHAT THE ANALYSIS ACCEPTS, A NODE LOADS.
//
// A directory name that cannot be mounted as a domain, and an automation the
// automation loader refuses, are refused here, where the author reads, rather
// than met by a node.

func TestADomainDirectoryNotExactlyADomainNameIsRefused(t *testing.T) {
	for _, name := range []string{"campaigns ", " acme", "Acme", "Campaigns", "campaigns_", "acme-two", "acme__two", "acmé"} {
		t.Run(name, func(t *testing.T) {
			p := validPackage()
			p["dsl/"+name+"/concepts.memql"] = file(validConcepts)
			p["dsl/"+name+"/memql.toml"] = file(languageLine)
			rep, err := Analyze(p, Options{})
			if err == nil || rep.OK {
				t.Fatalf("a DSL directory named %q was accepted (problems: %+v)", name, rep.Problems)
			}
			found := problemWithCode(rep, CodeDslDomainNameInvalid)
			if found == nil || !found.Fatal || found.Scope != "dsl/"+name {
				t.Fatalf("want a fatal %s scoped to dsl/%s: %+v", CodeDslDomainNameInvalid, name, rep.Problems)
			}
		})
	}
	// The control: names a domain may have.
	for _, name := range []string{"acme", "acme_two", "acme2"} {
		p := validPackage()
		delete(p, "dsl/acme/concepts.memql")
		delete(p, "dsl/acme/memql.toml")
		p["dsl/"+name+"/concepts.memql"] = file(validConcepts)
		p["dsl/"+name+"/memql.toml"] = file(languageLine)
		if rep, err := Analyze(p, Options{}); err != nil || !rep.OK {
			t.Errorf("a DSL directory named %q was refused: %v (problems: %+v)", name, err, rep.Problems)
		}
	}
}

func TestAnAutomationTheLoaderRefusesIsRefused(t *testing.T) {
	for why, body := range map[string]string{
		"its opening brace is on the next line": "/// An acme automation.\n@trigger(schedule=\"0 0 3 * * *\")\nautomation acmeNightlyBraces\n{\n  run := logic acmeNoop()\n}\n",
		"it has no trigger":                     "/// An acme automation.\nautomation acmeNightlyUntriggered {\n  run := logic acmeNoop()\n}\n",
	} {
		t.Run(why, func(t *testing.T) {
			p := validPackage()
			p["dsl/acme/automations.memql"] = file(body)
			p["dsl/acme/logic.memql"] = file("/// Does nothing.\nlogic acmeNoop {\n  return true\n}\n")
			rep, err := Analyze(p, Options{})
			if err == nil || rep.OK {
				t.Fatalf("an automation whose %s was accepted (problems: %+v)", why, rep.Problems)
			}
			if found := problemWithCode(rep, CodeDslRefusesBoot, "acme/automations.memql"); found == nil {
				t.Fatalf("want %s naming the automation's file: %+v", CodeDslRefusesBoot, rep.Problems)
			}
		})
	}
}
