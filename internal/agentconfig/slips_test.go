package agentconfig

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Slips in a config that check-config once let through, or put in the wrong place.

// Check the same bytes as check-config, with the package's in-memory web01
// machine and matching test identity. No scripts or system services run.
func slipReport(doc string) *Report {
	m := machineFS()
	m.certify("web01.infra.example.com")
	return CheckData([]byte(doc), m.files())
}

func slipProblem(t *testing.T, doc, field, reason string, wantLine bool) {
	t.Helper()
	r := slipReport(doc)
	for _, p := range r.Problems {
		if p.Field == field && strings.Contains(p.Msg, reason) && (!wantLine || p.Line > 0) {
			return
		}
	}
	if reason == "" {
		t.Errorf("expected rejection at %s, got problems=%v warnings=%v", field, r.Problems, r.Warnings)
		return
	}
	t.Errorf("wanted %q at %q, got problems=%v warnings=%v", reason, field, r.Problems, r.Warnings)
}

func TestFractionalVersion(t *testing.T) {
	doc := strings.Replace(base, "version: 1", "version: 1.9", 1)
	r := slipReport(doc)
	if r.OK() {
		t.Fatalf("version 1.9 accepted as %d, warnings=%v", r.Config.Version, r.Warnings)
	}
	slipProblem(t, doc, "version", "", true)
}

func TestShortestTimeout(t *testing.T) {
	for _, x := range []struct{ name, doc, field string }{
		{"step", strings.Replace(base, dnfCheck, dnfCheck+"        timeout: 500us\n", 1), "jobs.check.steps[list].timeout"},
		{"group", base + group + "check_timeout: 500us\n", "check_timeout"},
	} {
		t.Run(x.name, func(t *testing.T) {
			slipProblem(t, x.doc, x.field, "", false)
			r := slipReport(strings.Replace(x.doc, "500us", "1ms", 1))
			if !r.OK() {
				t.Errorf("1ms boundary rejected: %v", r.Problems)
			}
		})
	}
}

func TestRebootAskedForWithoutLease(t *testing.T) {
	// The pre-check is explicitly read-only. Only the patch's mark is missing.
	noMark := strings.Replace(base, "        lease: true\n"+dnfPatch, dnfPatch, 1) + group
	explicit := strings.Replace(noMark, preCheck, "lease: false\n        "+preCheck, 1)
	for _, x := range []struct {
		name, doc   string
		wantWarning bool
	}{
		{"both_omitted", noMark, true},
		{"only_patch_omitted", explicit, true},
		{"all_explicit", strings.Replace(explicit, dnfPatch, "        lease: false\n"+dnfPatch, 1), false},
		{"patch_protected", strings.Replace(explicit, dnfPatch, "        lease: true\n"+dnfPatch, 1), false},
	} {
		t.Run(x.name, func(t *testing.T) {
			r := slipReport(x.doc)
			if !r.OK() {
				t.Fatal(r.Problems)
			}
			found := slices.ContainsFunc(r.Warnings, func(p Problem) bool {
				return (p.Field == "jobs.patch.steps[reboot]" || p.Field == "jobs.patch.steps[patch]") && strings.Contains(p.Msg, "lease")
			})
			if found != x.wantWarning {
				first, _ := r.Config.Jobs["patch"].LeaseSteps()
				t.Errorf("first protected step=%s, want lease warning=%t, got warnings=%v", r.Config.Jobs["patch"].Steps[first].Name, x.wantWarning, r.Warnings)
			}
		})
	}
}

func TestServerAddressWithSpaces(t *testing.T) {
	for _, address := range []string{"patch01.infra.example.com :8443", " :8443", "patch01.infra.example.com:8443", "[::1]:8443"} {
		t.Run(address, func(t *testing.T) {
			doc := strings.Replace(base, "name: patch01.infra.example.com}", fmt.Sprintf("name: patch01.infra.example.com, address: %q}", address), 1)
			if strings.Contains(address, " ") {
				slipProblem(t, doc, "upkeep_server.address", "", false)
				return
			}
			if r := slipReport(doc); !r.OK() {
				t.Error(r.Problems)
			}
		})
	}
}

func TestUnknownAliasInComment(t *testing.T) {
	doc := "# use *health here\n" + strings.Replace(base, dnfCheck, "        run: *health\n", 1)
	line := 1 + strings.Count(doc[:strings.Index(doc, "run: *health")], "\n")
	r := slipReport(doc)
	if len(r.Problems) != 1 || r.Problems[0].Line != line || !strings.Contains(r.Problems[0].Msg, "names no anchor") || strings.Contains(r.Problems[0].Msg, "health") {
		t.Errorf("expected the unresolved alias on line %d, got %v", line, r.Problems)
	}
}
