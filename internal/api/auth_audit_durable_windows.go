//go:build windows

package api

func hardenAndVerifyDirPerms(string) error  { return nil }
func hardenAndVerifyFilePerms(string) error { return nil }
