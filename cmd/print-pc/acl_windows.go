//go:build windows

package main

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

const (
	seFileObject             = 1
	daclSecurityInformation  = 0x00000004
	aclSizeInformation       = 2
	accessAllowedAceType     = 0
	fileReadData             = 0x00000001
	fileReadEA               = 0x00000008
	fileReadAttributes       = 0x00000080
	readControl              = 0x00020000
	genericRead              = 0x80000000
	genericAll               = 0x10000000
	readAccessMask           = fileReadData | fileReadEA | fileReadAttributes | readControl | genericRead | genericAll
	allowedSIDRevision       = 1
	ntAuthority              = 5
	systemRID                = 18
	builtinDomainRID         = 32
	administratorsRID        = 544
)

var (
	aclAdvapi32DLL = syscall.NewLazyDLL("advapi32.dll")
	aclKernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	procGetNamedSecurityInfoW = aclAdvapi32DLL.NewProc("GetNamedSecurityInfoW")
	procGetAclInformation     = aclAdvapi32DLL.NewProc("GetAclInformation")
	procGetAce                = aclAdvapi32DLL.NewProc("GetAce")
	procLocalFree             = aclKernel32DLL.NewProc("LocalFree")
)

// CheckTokenFileACL refuses a config file that any account other than SYSTEM
// and Administrators can read. The config file holds the print PC token.
func CheckTokenFileACL(path string) error {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("config path is not valid: %w", err)
	}

	var owner, group, dacl, sacl, sd unsafe.Pointer
	r1, _, e1 := procGetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(seFileObject),
		uintptr(daclSecurityInformation),
		uintptr(unsafe.Pointer(&owner)),
		uintptr(unsafe.Pointer(&group)),
		uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&sacl)),
		uintptr(unsafe.Pointer(&sd)),
	)
	if r1 != 0 {
		if e1 == syscall.Errno(0) {
			return errors.New("cannot read the permissions of the config file")
		}
		return fmt.Errorf("cannot read the permissions of the config file: %w", e1)
	}
	if sd != nil {
		defer procLocalFree.Call(uintptr(sd))
	}
	if dacl == nil {
		return aclRefusal(path)
	}

	var info [3]uint32
	r1, _, e1 = procGetAclInformation.Call(
		uintptr(dacl),
		uintptr(unsafe.Pointer(&info[0])),
		uintptr(unsafe.Sizeof(info)),
		uintptr(aclSizeInformation),
	)
	if r1 == 0 {
		if e1 == syscall.Errno(0) {
			return errors.New("cannot read the config file permissions list")
		}
		return fmt.Errorf("cannot read the config file permissions list: %w", e1)
	}

	aceCount := info[0]
	for i := uint32(0); i < aceCount; i++ {
		var ace unsafe.Pointer
		r1, _, e1 = procGetAce.Call(
			uintptr(dacl),
			uintptr(i),
			uintptr(unsafe.Pointer(&ace)),
		)
		if r1 == 0 {
			if e1 == syscall.Errno(0) {
				return errors.New("cannot read the config file permissions entry")
			}
			return fmt.Errorf("cannot read the config file permissions entry: %w", e1)
		}
		if ace == nil {
			continue
		}
		header := unsafe.Slice((*byte)(ace), 4)
		aceType := header[0]
		aceSize := int(header[2]) | int(header[3])<<8
		if aceType != accessAllowedAceType {
			continue
		}
		if aceSize < 12 {
			continue
		}
		raw := unsafe.Slice((*byte)(ace), aceSize)
		mask := uint32(raw[4]) | uint32(raw[5])<<8 | uint32(raw[6])<<16 | uint32(raw[7])<<24
		if mask&readAccessMask == 0 {
			continue
		}
		if !isAllowedReadSID(raw[8:]) {
			return aclRefusal(path)
		}
	}
	return nil
}

func aclRefusal(path string) error {
	return fmt.Errorf(
		"the config file is readable by an account other than SYSTEM or Administrators; fix it with: icacls \"%s\" /inheritance:r /grant:r \"SYSTEM:(R)\" \"Administrators:(R)\"",
		path,
	)
}

// isAllowedReadSID reports whether sid is SYSTEM (S-1-5-18) or
// BUILTIN\Administrators (S-1-5-32-544). It reads the raw SID bytes.
func isAllowedReadSID(sid []byte) bool {
	if len(sid) < 8 {
		return false
	}
	if sid[0] != allowedSIDRevision {
		return false
	}
	count := int(sid[1])
	if count < 1 || len(sid) < 8+4*count {
		return false
	}
	if sid[2] != 0 || sid[3] != 0 || sid[4] != 0 || sid[5] != 0 || sid[6] != 0 || sid[7] != ntAuthority {
		return false
	}
	sub := func(i int) uint32 {
		off := 8 + 4*i
		return uint32(sid[off]) |
			uint32(sid[off+1])<<8 |
			uint32(sid[off+2])<<16 |
			uint32(sid[off+3])<<24
	}
	if count == 1 && sub(0) == systemRID {
		return true
	}
	if count == 2 && sub(0) == builtinDomainRID && sub(1) == administratorsRID {
		return true
	}
	return false
}
