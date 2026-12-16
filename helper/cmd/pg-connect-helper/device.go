package main

import (
	"errors"
	"syscall"

	"go.datum.net/connect-go"
)

// watchedDevice reports a failing Read or Write on the device. connect-go's
// Run does not exit when its device dies (it keeps reconnecting), so the
// helper has to notice. Write fails with EAFNOSUPPORT for a packet that is
// neither IPv4 nor IPv6; that is the provider's bad packet, not a dead
// stack, and is not reported.
type watchedDevice struct {
	connect.Device
	failed chan error
}

func (w *watchedDevice) Read(b [][]byte, sizes []int, off int) (int, error) {
	n, err := w.Device.Read(b, sizes, off)
	if err != nil {
		w.report(err)
	}
	return n, err
}

func (w *watchedDevice) Write(b [][]byte, off int) (int, error) {
	n, err := w.Device.Write(b, off)
	if err != nil && !errors.Is(err, syscall.EAFNOSUPPORT) {
		w.report(err)
	}
	return n, err
}

func (w *watchedDevice) report(err error) {
	select {
	case w.failed <- err:
	default:
	}
}
