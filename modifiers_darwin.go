package main

/*
#cgo LDFLAGS: -framework ApplicationServices
#include <ApplicationServices/ApplicationServices.h>

static int spot_command_down(void) {
	return (CGEventSourceFlagsState(kCGEventSourceStateCombinedSessionState) & kCGEventFlagMaskCommand) != 0;
}

static int spot_button_down(void) {
	return CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonLeft) ||
		CGEventSourceButtonState(kCGEventSourceStateCombinedSessionState, kCGMouseButtonRight);
}
*/
import "C"

// mouseModifiers reports whether Command and a mouse button are down.
func mouseModifiers() (command, button bool) {
	return C.spot_command_down() != 0, C.spot_button_down() != 0
}
