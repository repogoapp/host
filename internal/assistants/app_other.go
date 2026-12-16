//go:build !darwin || !cgo

package assistants

import "errors"

var errMacOnly = errors.New("assistants run only on a Mac")

func appPID(string) (int, error) { return 0, errMacOnly }

func readAppMenu(int, string) (menu, error) { return nil, errMacOnly }

func pressAppMenu(int, string, string) error { return errMacOnly }
