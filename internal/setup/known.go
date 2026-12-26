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

// PutOut is a key that a quarantine put out. The Upkeep server refuses it also when the list has it, under this name or another one: whoever
// may have it is the same.
type PutOut struct {
	Agent string    `json:"agent"`
	Key   keys.Hash `json:"key"`
	At    int64     `json:"at"` // Unix milliseconds
	Newer *Newer    `json:"newer,omitempty"`
	Goes  bool      `json:"goes,omitempty"` // the quarantine goes on, and is what refuses this name
	Of    string    `json:"of,omitempty"`   // the name that it was put out with, if Agent is another one that the list has it for
}

// AsAnothers is what out, all entries of one key, says of an agent that is not the one that it was put out with, or nil.
func AsAnothers(agent string, out []PutOut) *PutOut {
	var last *PutOut
	for _, o := range out {
		if o.Agent != agent && (last == nil || o.At > last.At) {
			last = &PutOut{Agent: agent, Key: o.Key, At: o.At, Of: o.Agent}
		}
	}
	return last
}

// Refuses is why the server refuses an agent with that key, whose entries out are, or nil. Its own quarantine is not in it.
func Refuses(agent string, out []PutOut) *PutOut {
	for _, o := range out {
		if o.Agent == agent && !o.Goes {
			return &o
		}
	}
	return AsAnothers(agent, out)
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
			"which sudo upkeep-agent key prints on that machine, and see what wrote the old one", o.Key.Short(), when(o.At), n.Key.Short(), until)
	}
	if o.Of != "" {
		return fmt.Sprintf("the list of machines has a key for it, %s, that a quarantine of %s put out on %s. Put in the line that sudo upkeep-agent key prints on that machine. If that has the same key, it needs another one: sudo upkeep-agent key --new there, once its agent is stopped",
			o.Key.Short(), o.Of, when(o.At))
	}
	return fmt.Sprintf("a quarantine put its key, %s, out on %s. If the machine is gone for good, take its line out. Else it needs another key: sudo upkeep-agent key --new on that machine, once its agent is stopped", o.Key.Short(), when(o.At))
}
