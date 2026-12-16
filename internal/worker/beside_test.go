package worker

import (
	"slices"
	"testing"
)

func TestPortsOfTheEnclavesServicesAreTheOnesAWorkerMayReach(t *testing.T) {
	for _, held := range []struct {
		beside Beside
		want   []uint16
	}{
		{Beside{}, nil},
		{Beside{Responder: "http://chat:8081/v1/chat/completions"}, []uint16{8081}},
		{Beside{Responder: "http://chat/v1/chat/completions", Credentials: "https://chat/credentials"}, []uint16{80, 443}},
		{Beside{Credentials: "http://[::1]:9000/credentials"}, []uint16{9000}},
	} {
		if ports, err := held.beside.Ports(); err != nil || !slices.Equal(ports, held.want) {
			t.Errorf("%+v: ports %v, error %v, want %v", held.beside, ports, err, held.want)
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
		for _, beside := range []Beside{{Responder: address}, {Credentials: address}} {
			if ports, err := beside.Ports(); err == nil {
				t.Errorf("%+v was taken, with the ports %v", beside, ports)
			}
		}
	}
}
