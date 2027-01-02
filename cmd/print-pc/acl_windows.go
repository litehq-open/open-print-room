//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	seFileObject                        = 1
	ownerSecurityInformation            = 0x00000001
	daclSecurityInformation             = 0x00000004
	aclSizeInformation                  = 2
	accessAllowedAceType                = 0
	accessDeniedAceType                 = 1
	systemAuditAceType                  = 2
	systemAlarmAceType                  = 3
	accessAllowedObjectAceType          = 5
	accessDeniedObjectAceType           = 6
	systemAuditObjectAceType            = 7
	systemAlarmObjectAceType            = 8
	accessAllowedCallbackAceType        = 9
	accessDeniedCallbackAceType         = 10
	accessAllowedCallbackObjectAceType  = 11
	accessDeniedCallbackObjectAceType   = 12
	systemAuditCallbackAceType          = 13
	systemAlarmCallbackAceType          = 14
	systemAuditCallbackObjectAceType    = 15
	systemAlarmCallbackObjectAceType    = 16
	systemMandatoryLabelAceType         = 17
	systemResourceAttributeAceType      = 18
	systemScopedPolicyIDAceType         = 19
	aceObjectTypePresent                = 0x00000001
	aceInheritedObjectTypePresent       = 0x00000002
	fileReadData                        = 0x00000001
	fileWriteData                       = 0x00000002
	fileReadEA                          = 0x00000008
	fileWriteEA                         = 0x00000010
	fileAppendData                      = 0x00000004
	fileExecute                         = 0x00000020
	fileDeleteChild                     = 0x00000040
	fileReadAttributes                  = 0x00000080
	fileWriteAttributes                 = 0x00000100
	deleteAccess                        = 0x00010000
	readControl                         = 0x00020000
	writeDACL                           = 0x00040000
	writeOwner                          = 0x00080000
	synchronize                         = 0x00100000
	genericRead                         = 0x80000000
	genericWrite                        = 0x40000000
	genericAll                          = 0x10000000
	genericExecute                      = 0x20000000
	accessSystemSecurity                = 0x01000000
	readAccessMask                      = fileReadData | fileWriteData | fileAppendData |
		fileExecute | fileDeleteChild | fileReadEA | fileWriteEA |
		fileReadAttributes | fileWriteAttributes | deleteAccess | readControl |
		writeDACL | writeOwner | synchronize | genericRead | genericWrite |
		genericAll | genericExecute | accessSystemSecurity
	allowedSIDRevision                  = 1
	maxSIDSubAuthorities                = 15
	ntAuthority                         = 5
	systemRID                           = 18
	builtinDomainRID                    = 32
	administratorsRID                   = 544
	fileAttributeReparsePoint           = 0x00000400
	invalidFileAttributes               = 0xFFFFFFFF
)

var (
	aclAdvapi32DLL = syscall.NewLazyDLL("advapi32.dll")
	aclKernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	procGetNamedSecurityInfoW = aclAdvapi32DLL.NewProc("GetNamedSecurityInfoW")
	procGetAclInformation     = aclAdvapi32DLL.NewProc("GetAclInformation")
	procGetAce                = aclAdvapi32DLL.NewProc("GetAce")
	procGetFileAttributesW    = aclKernel32DLL.NewProc("GetFileAttributesW")
	procLocalFree             = aclKernel32DLL.NewProc("LocalFree")

	// Variables so tests can simulate a link or a foreign owner.
	pathIsReparsePoint = realPathIsReparsePoint
	pathOwnerAllowed   = realPathOwnerAllowed
)

// realPathIsReparsePoint reports whether path is a junction, symlink or mount
// point; GetFileAttributesW does not follow the last path component.
func realPathIsReparsePoint(path string) (bool, error) {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false, errors.New("protected path is not valid")
	}
	attrs, _, e1 := procGetFileAttributesW.Call(uintptr(unsafe.Pointer(pathPtr)))
	if uint32(attrs) == invalidFileAttributes {
		if e1 == syscall.Errno(0) {
			e1 = errors.New("cannot inspect protected path")
		}
		return false, e1
	}
	return uint32(attrs)&fileAttributeReparsePoint != 0, nil
}

// realPathOwnerAllowed reports whether path is owned by SYSTEM or Administrators.
func realPathOwnerAllowed(path string) (bool, error) {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false, errors.New("protected path is not valid")
	}
	var owner, group, dacl, sacl, sd unsafe.Pointer
	r1, _, e1 := procGetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(seFileObject),
		uintptr(ownerSecurityInformation),
		uintptr(unsafe.Pointer(&owner)),
		uintptr(unsafe.Pointer(&group)),
		uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&sacl)),
		uintptr(unsafe.Pointer(&sd)),
	)
	if r1 != 0 {
		if e1 == syscall.Errno(0) {
			e1 = errors.New("cannot read the owner of the protected path")
		}
		return false, e1
	}
	if sd != nil {
		defer procLocalFree.Call(uintptr(sd))
	}
	return isAllowedReadSID(sidBytes(owner)), nil
}

// checkConfigFolderRootPlatform refuses a config folder outside the program
// folder and %ProgramData%\Open Print Room before anything is locked, read or
// sent. It uses the same roots and message as install.
func checkConfigFolderRootPlatform(dir string) error {
	installRoot, dataRoot, err := installRoots()
	if err != nil {
		return err
	}
	if !pathInsideAny(dir, installRoot, dataRoot) {
		return installPathError("the config file", installRoot, dataRoot)
	}
	return nil
}

// lockConfigFolderPlatform creates the config folder if it is missing and
// locks it to SYSTEM and Administrators with the same icacls rule as install.
func lockConfigFolderPlatform(dir string) error {
	if err := secureFolder(dir); err != nil {
		return fmt.Errorf("config folder could not be secured: %w", err)
	}
	return nil
}

// checkConfigFolderRulePlatform refuses a config folder that is a link or is
// owned by an account other than SYSTEM or Administrators.
func checkConfigFolderRulePlatform(dir string) error {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot inspect the config folder %s", dir)
	}
	isLink, err := pathIsReparsePoint(dir)
	if err != nil {
		return fmt.Errorf("cannot inspect the config folder %s", dir)
	}
	if isLink {
		return fmt.Errorf("the config folder %s is a link (junction, symlink or mount point); Open Print Room refuses links and stops", dir)
	}
	allowed, err := pathOwnerAllowed(dir)
	if err != nil {
		return fmt.Errorf("cannot read the owner of the config folder %s", dir)
	}
	if !allowed {
		return aclOwnerRefusal(dir)
	}
	if !info.IsDir() {
		return errors.New("config folder is not a directory")
	}
	return nil
}

// checkConfigFileRulePlatform refuses a config file that is not a regular file
// inside the config folder, is a link, or is owned by an account other than
// SYSTEM or Administrators.
func checkConfigFileRulePlatform(path, dir string) error {
	if !pathInside(dir, path) || samePath(dir, path) {
		return errors.New("config file is not inside the config folder")
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.New("cannot inspect the config file")
	}
	isLink, err := pathIsReparsePoint(path)
	if err != nil {
		return errors.New("cannot inspect the config file")
	}
	if isLink {
		return errors.New("config file is a link")
	}
	allowed, err := pathOwnerAllowed(path)
	if err != nil {
		return errors.New("cannot read the owner of the config file")
	}
	if !allowed {
		return errors.New("config file is owned by an account other than SYSTEM or Administrators")
	}
	if !info.Mode().IsRegular() {
		return errors.New("config file is not a regular file")
	}
	return nil
}

// CheckTokenFileACL refuses a config file that any account other than SYSTEM
// and Administrators can read, or that is owned by any other account. The
// owner can always rewrite the DACL, so the owner is checked too. The config
// file holds the print PC token.
func CheckTokenFileACL(path string) error {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("config path is not valid: %w", err)
	}

	var owner, group, dacl, sacl, sd unsafe.Pointer
	r1, _, e1 := procGetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(seFileObject),
		uintptr(ownerSecurityInformation|daclSecurityInformation),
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
	if !isAllowedReadSID(sidBytes(owner)) {
		return aclOwnerRefusal(path)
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
			return aclRefusal(path)
		}
		header := unsafe.Slice((*byte)(ace), 4)
		aceSize := int(header[2]) | int(header[3])<<8
		if aceSize < 8 {
			return aclRefusal(path)
		}
		raw := unsafe.Slice((*byte)(ace), aceSize)
		if disallowed, ok := aceDisallowedRead(raw); !ok || disallowed {
			return aclRefusal(path)
		}
	}
	return nil
}

// aceDisallowedRead reports whether a raw ACE grants read access to an account
// other than SYSTEM or Administrators. ok is false for a malformed or unknown
// ACE, which the caller refuses conservatively.
func aceDisallowedRead(raw []byte) (disallowed bool, ok bool) {
	if len(raw) < 8 {
		return true, false
	}
	switch raw[0] {
	case accessAllowedAceType, accessAllowedObjectAceType, accessAllowedCallbackAceType, accessAllowedCallbackObjectAceType:
		sidOffset := 8
		if raw[0] == accessAllowedObjectAceType || raw[0] == accessAllowedCallbackObjectAceType {
			if len(raw) < 12 {
				return true, false
			}
			flags := uint32(raw[8]) | uint32(raw[9])<<8 | uint32(raw[10])<<16 | uint32(raw[11])<<24
			sidOffset = 12
			if flags&aceObjectTypePresent != 0 {
				sidOffset += 16
			}
			if flags&aceInheritedObjectTypePresent != 0 {
				sidOffset += 16
			}
		}
		if len(raw) < sidOffset+8 {
			return true, false
		}
		mask := uint32(raw[4]) | uint32(raw[5])<<8 | uint32(raw[6])<<16 | uint32(raw[7])<<24
		if mask&readAccessMask == 0 {
			return false, true
		}
		if !isAllowedReadSID(raw[sidOffset:]) {
			return true, true
		}
		return false, true
	case accessDeniedAceType, accessDeniedObjectAceType, accessDeniedCallbackAceType, accessDeniedCallbackObjectAceType,
		systemAuditAceType, systemAlarmAceType, systemAuditObjectAceType, systemAlarmObjectAceType,
		systemAuditCallbackAceType, systemAlarmCallbackAceType, systemAuditCallbackObjectAceType, systemAlarmCallbackObjectAceType,
		systemMandatoryLabelAceType, systemResourceAttributeAceType, systemScopedPolicyIDAceType:
		// Deny, audit, label and attribute ACEs do not grant read access.
		return false, true
	default:
		// An unknown ACE type is refused rather than assumed harmless.
		return true, false
	}
}

func aclRefusal(path string) error {
	permissions := "(F)"
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		permissions = "(OI)(CI)(F)"
	}
	return fmt.Errorf(
		"the protected path is readable or writable by an account other than SYSTEM or Administrators; fix it with: icacls \"%s\" /reset && icacls \"%s\" /inheritance:r /grant:r \"*S-1-5-18:%s\" \"*S-1-5-32-544:%s\"",
		path, path, permissions, permissions,
	)
}

func aclOwnerRefusal(path string) error {
	return fmt.Errorf(
		"the protected path is owned by an account other than SYSTEM (*S-1-5-18) or Administrators (*S-1-5-32-544); fix it with: icacls \"%s\" /setowner \"*S-1-5-18\"",
		path,
	)
}

// sidBytes returns the raw bytes of a SID, or nil when the SID is malformed.
func sidBytes(sid unsafe.Pointer) []byte {
	if sid == nil {
		return nil
	}
	header := unsafe.Slice((*byte)(sid), 8)
	if header[0] != allowedSIDRevision {
		return nil
	}
	count := int(header[1])
	if count < 1 || count > maxSIDSubAuthorities {
		return nil
	}
	return unsafe.Slice((*byte)(sid), 8+4*count)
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
