//go:build !linux && !darwin

package proc

func bootSession() string { return "" }
