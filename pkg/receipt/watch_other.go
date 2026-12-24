//go:build !linux

package receipt

import "context"

func Watch(context.Context, Config, func(Receipt)) error { return ErrUnsupportedOS }
