package main

/*
#cgo CFLAGS: -Wno-deprecated-declarations
#cgo LDFLAGS: -framework CoreFoundation -framework Security
#include <Security/Security.h>
#include <stdlib.h>
#include <string.h>

// Queries name the login keychain explicitly (kSecMatchSearchList), so a
// different default keychain or an item of the same name in another
// keychain is never used.
static CFMutableDictionaryRef spot_query(SecKeychainRef kc, const char *service, const char *account) {
	CFMutableDictionaryRef q = CFDictionaryCreateMutable(NULL, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFStringRef s = CFStringCreateWithCString(NULL, service, kCFStringEncodingUTF8);
	CFStringRef a = CFStringCreateWithCString(NULL, account, kCFStringEncodingUTF8);
	CFArrayRef list = CFArrayCreate(NULL, (const void **)&kc, 1, &kCFTypeArrayCallBacks);
	CFDictionarySetValue(q, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(q, kSecAttrService, s);
	CFDictionarySetValue(q, kSecAttrAccount, a);
	CFDictionarySetValue(q, kSecMatchSearchList, list);
	CFRelease(s);
	CFRelease(a);
	CFRelease(list);
	return q;
}

static OSStatus spot_get(const char *path, const char *service, const char *account, void **data, long *len) {
	SecKeychainRef kc;
	OSStatus st = SecKeychainOpen(path, &kc);
	if (st != errSecSuccess) return st;
	CFMutableDictionaryRef q = spot_query(kc, service, account);
	CFDictionarySetValue(q, kSecReturnData, kCFBooleanTrue);
	CFDictionarySetValue(q, kSecMatchLimit, kSecMatchLimitOne);
	CFTypeRef out = NULL;
	st = SecItemCopyMatching(q, &out);
	CFRelease(q);
	CFRelease(kc);
	if (st != errSecSuccess) return st;
	*len = CFDataGetLength((CFDataRef)out);
	*data = malloc(*len);
	memcpy(*data, CFDataGetBytePtr((CFDataRef)out), *len);
	CFRelease(out);
	return errSecSuccess;
}

// spot_put updates the item in place, so a failure keeps the old value, and
// adds it to the login keychain when it does not exist yet.
static OSStatus spot_put(const char *path, const char *service, const char *account, const char *label, const void *data, long len) {
	SecKeychainRef kc;
	OSStatus st = SecKeychainOpen(path, &kc);
	if (st != errSecSuccess) return st;
	CFDataRef d = CFDataCreate(NULL, data, len);
	CFMutableDictionaryRef q = spot_query(kc, service, account);
	CFMutableDictionaryRef upd = CFDictionaryCreateMutable(NULL, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(upd, kSecValueData, d);
	st = SecItemUpdate(q, upd);
	CFRelease(upd);
	CFRelease(q);
	if (st == errSecItemNotFound) {
		CFMutableDictionaryRef add = spot_query(kc, service, account);
		CFStringRef l = CFStringCreateWithCString(NULL, label, kCFStringEncodingUTF8);
		CFDictionaryRemoveValue(add, kSecMatchSearchList);
		CFDictionarySetValue(add, kSecUseKeychain, kc);
		CFDictionarySetValue(add, kSecAttrLabel, l);
		CFDictionarySetValue(add, kSecValueData, d);
		st = SecItemAdd(add, NULL);
		CFRelease(l);
		CFRelease(add);
	}
	CFRelease(d);
	CFRelease(kc);
	return st;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"
)

// The service account key lives in the login keychain as a generic password
// of this service, with the project id as its account. spot creates the
// item, so macOS lets only the spot binary read it without asking.
const keychainService = "code-on-the-spot"

func loginKeychain() (*C.char, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return C.CString(filepath.Join(home, "Library", "Keychains", "login.keychain-db")), nil
}

func keychainError(st C.OSStatus) error {
	msg := C.SecCopyErrorMessageString(st, nil)
	if msg == 0 {
		return fmt.Errorf("keychain error %d", int(st))
	}
	defer C.CFRelease(C.CFTypeRef(msg))
	buf := make([]byte, 256)
	if C.CFStringGetCString(msg, (*C.char)(unsafe.Pointer(&buf[0])), C.CFIndex(len(buf)), C.kCFStringEncodingUTF8) == 0 {
		return fmt.Errorf("keychain error %d", int(st))
	}
	text := C.GoString((*C.char)(unsafe.Pointer(&buf[0])))
	if st == C.errSecAuthFailed || st == C.errSecUserCanceled {
		return fmt.Errorf("%w: %s", errKeychainRefused, text)
	}
	return fmt.Errorf("keychain: %s", text)
}

func loadKey(project string) ([]byte, error) {
	key, err := keychainLoad(keychainService, project)
	if errors.Is(err, errNotInKeychain) {
		return nil, errNoKey
	}
	return key, err
}

func saveKey(project string, key []byte) error {
	return keychainSave(keychainService, project, "spot service account key ("+project+")", key)
}

// keychainLoad reads a generic password from the login keychain.
func keychainLoad(service, account string) ([]byte, error) {
	path, err := loginKeychain()
	if err != nil {
		return nil, err
	}
	defer C.free(unsafe.Pointer(path))
	s, acc := C.CString(service), C.CString(account)
	defer C.free(unsafe.Pointer(s))
	defer C.free(unsafe.Pointer(acc))
	var data unsafe.Pointer
	var n C.long
	st := C.spot_get(path, s, acc, &data, &n)
	if st == C.errSecItemNotFound {
		return nil, errNotInKeychain
	}
	if st != C.errSecSuccess {
		return nil, keychainError(st)
	}
	defer C.free(data)
	return C.GoBytes(data, C.int(n)), nil
}

// keychainSave writes a generic password to the login keychain. spot
// creates the item, so macOS lets only the spot binary read it without
// asking.
func keychainSave(service, account, label string, data []byte) error {
	path, err := loginKeychain()
	if err != nil {
		return err
	}
	defer C.free(unsafe.Pointer(path))
	s, acc, l := C.CString(service), C.CString(account), C.CString(label)
	defer C.free(unsafe.Pointer(s))
	defer C.free(unsafe.Pointer(acc))
	defer C.free(unsafe.Pointer(l))
	d := C.CBytes(data)
	defer C.free(d)
	if st := C.spot_put(path, s, acc, l, d, C.long(len(data))); st != C.errSecSuccess {
		return keychainError(st)
	}
	return nil
}
