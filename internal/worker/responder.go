package worker

import (
	"cmp"
	"errors"
	"net/url"
	"strconv"
)

// responderPorts are the ports of a responder whose address names none.
var responderPorts = map[string]string{"http": "80", "https": "443"}

// ResponderPort returns the TCP port of the enclave's own service for
// replies at address, an http or https URL, and 0 for no address.
func ResponderPort(address string) (uint16, error) {
	if address == "" {
		return 0, nil
	}
	parsed, err := url.Parse(address)
	if err != nil {
		return 0, errors.New("the responder's address is not a URL")
	}
	standard, known := responderPorts[parsed.Scheme]
	if !known || parsed.Hostname() == "" || parsed.User != nil {
		return 0, errors.New("the responder's address must be an http or https URL of a host")
	}
	port, err := strconv.ParseUint(cmp.Or(parsed.Port(), standard), 10, 16)
	if err != nil || port == 0 {
		return 0, errors.New("the responder's address names no usable port")
	}
	return uint16(port), nil
}
