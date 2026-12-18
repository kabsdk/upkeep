package sealed

import "testing"

func TestTooLong(t *testing.T) {
	for _, c := range []struct {
		m    Message
		long bool
	}{
		{Message{}, false},
		{Message{Body: make([]byte, MaxBody), Cert: make([]byte, MaxCert), Sig: make([]byte, MaxSig)}, false},
		{Message{Body: make([]byte, MaxBody+1)}, true},
		{Message{Cert: make([]byte, MaxCert+1)}, true},
		{Message{Sig: make([]byte, MaxSig+1)}, true},
	} {
		if c.m.TooLong() != c.long {
			t.Errorf("%d, %d, %d: %v", len(c.m.Body), len(c.m.Cert), len(c.m.Sig), !c.long)
		}
	}
}
