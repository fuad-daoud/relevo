//go:build !linux && !darwin

package convert

import "errors"

func swap(_, _ string) error { return errors.ErrUnsupported }
