//go:build !darwin || !cgo

package assistants

import (
	"context"
	"errors"
)

var errMacOnly = errors.New("assistants run only on a Mac")

func appPID(string) (int, error) { return 0, errMacOnly }

func appValues(int, string, string) ([]string, error) { return nil, errMacOnly }

func readAppMenu(int, string) (menu, error) { return nil, errMacOnly }

func pressAppMenu(int, string, string) error { return errMacOnly }

func pressAppButton(int, string) error { return errMacOnly }

func readOverlay(context.Context, int) (string, error) { return "", errMacOnly }
