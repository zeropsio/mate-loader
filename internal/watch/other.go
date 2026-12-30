//go:build !linux

package watch

import (
	"context"
	"errors"
)

func Run(context.Context, Config) error { return errors.New("watch runs on linux only") }
