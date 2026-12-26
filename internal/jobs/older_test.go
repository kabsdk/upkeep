package jobs

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// What 0.1.0 knows in run.json. It takes a run with any other field for one that it cannot read, and blocks the machine over it, as when
// one goes back to it (decisions 76 and 84).
var in010 = map[string]string{
	"Run": "format run by started boot_id plan unblocks hand max_output cut ignore_reboot_limit pending phase step try passed next command running began quiet " +
		"step_since wait_until used away waited lost unwritten held guard confirm checking reboots reboot_by aborted_by early result why needs ended steps facts",
	"Plan":          "steps lease_from lease_to no_return closing",
	"Step":          "name run reboot undo timeout every for passes shared check_timeout",
	"StepRecord":    "started ended tries commands passed failed undo note warning",
	"PendingReboot": "run step since boot_id",
	"factsFile":     "before after dropped",
	"factInFile":    "value step at",
}

func TestAnOlderAgentReadsARun(t *testing.T) {
	here, seen := reflect.TypeFor[Run]().PkgPath(), map[string]bool{}
	var look func(reflect.Type)
	look = func(is reflect.Type) {
		switch is.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Map:
			look(is.Elem())
			return
		case reflect.Struct:
		default:
			return
		}
		if is == reflect.TypeFor[Facts]() { // see MarshalJSON
			is = reflect.TypeFor[factsFile]()
		}
		if is.PkgPath() != here || seen[is.Name()] {
			return
		}
		seen[is.Name()] = true
		for f := range is.Fields() {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "-" {
				continue
			}
			if !slices.Contains(strings.Fields(in010[is.Name()]), name) {
				t.Errorf("0.1.0 does not know %s of %s, and blocks the machine", name, is.Name())
			}
			look(f.Type)
		}
	}
	look(reflect.TypeFor[Run]())
	if len(seen) != len(in010) {
		t.Errorf("only %v was looked at", seen)
	}
}
