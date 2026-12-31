//go:build !linux && !windows && !darwin

package agent

import "errors"

func installService(name, _ string) (string, error) {
	if name == "" {
		return "", errors.New("Config.Name field is required.")
	}
	return "", errors.New("service install not supported on this platform")
}

func removeService(name, _ string) (string, error) {
	if name == "" {
		return "", errors.New("Config.Name field is required.")
	}
	return "", errors.New("service remove not supported on this platform")
}
