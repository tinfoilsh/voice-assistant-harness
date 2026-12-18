package worker

import (
	"cmp"
	"errors"
	"net/url"
	"strconv"
)

// besidePorts are the ports of a service whose address names none.
var besidePorts = map[string]string{"http": "80", "https": "443"}

// Beside names the services of the same enclave that a worker uses, each by
// an http or https URL, or empty when the enclave has none: Responder writes
// the replies in place of the router's language model, and Credentials
// trades a caller's credential for what the model services are shown.
type Beside struct {
	Responder   string
	Credentials string
}

// Ports returns the TCP ports of the services, which a worker may connect
// to besides the model services'.
func (b Beside) Ports() ([]uint16, error) {
	var ports []uint16
	for _, address := range []string{b.Responder, b.Credentials} {
		if address == "" {
			continue
		}
		port, err := besidePort(address)
		if err != nil {
			return nil, err
		}
		ports = append(ports, port)
	}
	return ports, nil
}

func besidePort(address string) (uint16, error) {
	parsed, err := url.Parse(address)
	if err != nil {
		return 0, errors.New("the address of a service of the enclave is not a URL")
	}
	standard, known := besidePorts[parsed.Scheme]
	if !known || parsed.Hostname() == "" || parsed.User != nil {
		return 0, errors.New("the address of a service of the enclave must be an http or https URL of a host")
	}
	port, err := strconv.ParseUint(cmp.Or(parsed.Port(), standard), 10, 16)
	if err != nil || port == 0 {
		return 0, errors.New("the address of a service of the enclave names no usable port")
	}
	return uint16(port), nil
}
