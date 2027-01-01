//go:build windows

package service

import (
	"errors"

	"golang.org/x/sys/windows/registry"
)

type defaultWinRegBackend struct{}

func (defaultWinRegBackend) Supported(platform string) bool {
	return platform == "win32" && !isIsolated()
}

func (defaultWinRegBackend) Get() (string, bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, WindowsRunKey, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer k.Close()
	val, _, err := k.GetStringValue(WindowsValueName)
	if err != nil {
		return "", false
	}
	return val, true
}

func (defaultWinRegBackend) Set(commandLine string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, WindowsRunKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(WindowsValueName, commandLine)
}

func (defaultWinRegBackend) Delete() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, WindowsRunKey, registry.SET_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	err = k.DeleteValue(WindowsValueName)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return false
		}
		return false
	}
	return true
}
