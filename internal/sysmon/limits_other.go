//go:build !linux

package sysmon

func readResourceLimits() *ResourceLimits { return nil }
