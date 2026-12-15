//go:build !darwin

package main

func mouseModifiers() (command, button bool) { return false, false }
