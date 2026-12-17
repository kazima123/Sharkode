//go:build !windows

package main

import (
	"context"
	"io"
)

func serviceStatus() secureServiceState { return notInstalled }
func openSecureServicePipe(context.Context) (io.ReadWriteCloser, error) {
	return nil, errSecureUnavailable
}
func installSecureService() error              { return errSecureUnavailable }
func uninstallSecureService() error            { return errSecureUnavailable }
func startSecureService() error                { return errSecureUnavailable }
func launchElevatedServiceAction(string) error { return errSecureUnavailable }
func runSecureService() error                  { return errSecureUnavailable }
func runSecureHelper(string) error             { return errSecureUnavailable }
