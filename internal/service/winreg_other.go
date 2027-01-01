//go:build !windows

package service

import "errors"

type defaultWinRegBackend struct{}

func (defaultWinRegBackend) Supported(platform string) bool {
	return false
}

func (defaultWinRegBackend) Get() (string, bool) {
	return "", false
}

func (defaultWinRegBackend) Set(commandLine string) error {
	return errors.New("windows registry is unavailable on this platform")
}

func (defaultWinRegBackend) Delete() bool {
	return false
}
