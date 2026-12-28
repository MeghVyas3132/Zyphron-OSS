//go:build !linux

package runtime

func signalProcess(int, string, string) bool { return false }
