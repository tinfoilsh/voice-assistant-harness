package worker

import "testing"

func TestResponderPortIsTheOneAWorkerMayReach(t *testing.T) {
	for address, want := range map[string]uint16{
		"":                                      0,
		"http://chat:8081/v1/chat/completions":  8081,
		"http://chat/v1/chat/completions":       80,
		"https://chat/v1/chat/completions":      443,
		"http://[::1]:9000/v1/chat/completions": 9000,
	} {
		if port, err := ResponderPort(address); err != nil || port != want {
			t.Errorf("%q: port %d, error %v, want %d", address, port, err, want)
		}
	}
	for _, address := range []string{
		"chat:8081",
		"//chat:8081/v1",
		"ftp://chat:21/replies",
		"http:///v1/chat/completions",
		"http://key@chat:8081/v1",
		"http://chat:0/v1",
		"http://chat:99999/v1",
		"http://chat:port/v1",
	} {
		if port, err := ResponderPort(address); err == nil {
			t.Errorf("%q was taken, with port %d", address, port)
		}
	}
}
