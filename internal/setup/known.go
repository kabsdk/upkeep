package setup

import (
	"fmt"

	"github.com/kabsdk/upkeep/internal/keys"
)

// Known is what the Upkeep server knows of the agents' keys, whatever the file says meanwhile.
type Known struct {
	// The agents whose keys it goes by now or, without Now, those with a key in the last list that it could use.
	Agents []string `json:"agents"`
	Now    bool     `json:"now"`
	Out    []PutOut `json:"out,omitempty"`
}

// PutOut is a key that a quarantine put out, which has ended since. The Upkeep server refuses it also when the list has it.
type PutOut struct {
	Agent string    `json:"agent"`
	Key   keys.Hash `json:"key"`
	At    int64     `json:"at"` // Unix milliseconds
	Newer *Newer    `json:"newer,omitempty"`
}

// Newer is the key that the list had in place of the old one until that came back. So the list is what is wrong, and not the machine. If the
// agent had left the list meanwhile, there is none: nobody should let it in again.
type Newer struct {
	Key   keys.Hash `json:"key"`
	Until int64     `json:"until,omitempty"` // when the list lost it, in Unix milliseconds
}

// Why is why the server refuses the agent, if the list has that key. when writes a time.
func (o PutOut) Why(when func(int64) string) string {
	if n := o.Newer; n != nil {
		until := ""
		if n.Until != 0 {
			until = ", which the list had until " + when(n.Until)
		}
		return fmt.Sprintf("the list of machines has an old key for it again, %s, which a quarantine put out on %s. Its key is %s%s: put that line back, "+
			"which sudo upkeep key prints on that machine, and see what wrote the old one", o.Key.Short(), when(o.At), n.Key.Short(), until)
	}
	return fmt.Sprintf("a quarantine put its key, %s, out on %s. If the machine is gone for good, take its line out. Else it needs another key: sudo upkeep key --new on that machine, once its agent is stopped", o.Key.Short(), when(o.At))
}
