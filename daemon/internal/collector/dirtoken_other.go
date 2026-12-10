//go:build !linux

package collector

func directoryBirthToken(string) string { return "" }
