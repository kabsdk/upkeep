package sealed

import "testing"

func TestTooLong(t *testing.T) {
	for _, c := range []struct {
		m    Message
		long bool
	}{
		{Message{}, false},
		{Message{Body: make([]byte, MaxBody), Key: make([]byte, KeySize), Sig: make([]byte, SigSize)}, false},
		{Message{Body: make([]byte, MaxBody+1)}, true},
		{Message{Key: make([]byte, KeySize+1)}, true},
		{Message{Sig: make([]byte, SigSize+1)}, true},
	} {
		if c.m.TooLong() != c.long {
			t.Errorf("%d, %d, %d: %v", len(c.m.Body), len(c.m.Key), len(c.m.Sig), !c.long)
		}
	}
}
