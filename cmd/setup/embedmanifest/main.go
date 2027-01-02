// Command embedmanifest adds a Windows application manifest to a PE
// executable that was built without resources. It writes a .rsrc section
// with one RT_MANIFEST entry and updates the PE headers, using only the
// standard library.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
)

const (
	peDOSMagic              = 0x5a4d
	peSignature             = 0x00004550
	optionalHeaderPE32      = 0x10b
	optionalHeaderPE32Plus  = 0x20b
	resourceDirectoryIndex  = 2
	rtManifest              = 24
	manifestResourceID      = 1
	manifestLanguage        = 0x0409
	sectionHeaderSize       = 40
	coffHeaderSize          = 20
	sectionInitializedData  = 0x00000040
	sectionMemRead          = 0x40000000
	resourceCharacteristics = sectionInitializedData | sectionMemRead
)

func main() {
	manifestPath := flag.String("manifest", "", "path to the Windows manifest file")
	exePath := flag.String("exe", "", "path to the PE executable to update")
	checkPath := flag.String("check", "", "path to a PE executable to check for the administrator manifest")
	flag.Parse()

	if *checkPath != "" {
		data, err := os.ReadFile(*checkPath)
		if err != nil {
			fail(err)
		}
		ok, err := hasAdministratorManifest(data)
		if err != nil {
			fail(err)
		}
		if !ok {
			fail(errors.New("administrator manifest not found"))
		}
		fmt.Println("administrator manifest ok")
		return
	}
	if *manifestPath == "" || *exePath == "" {
		flag.Usage()
		os.Exit(2)
	}
	manifest, err := os.ReadFile(*manifestPath)
	if err != nil {
		fail(err)
	}
	data, err := os.ReadFile(*exePath)
	if err != nil {
		fail(err)
	}
	updated, err := embedManifest(data, manifest)
	if err != nil {
		fail(err)
	}
	info, err := os.Stat(*exePath)
	if err != nil {
		fail(err)
	}
	if err := os.WriteFile(*exePath, updated, info.Mode().Perm()); err != nil {
		fail(err)
	}
	fmt.Printf("embedded manifest in %s\n", *exePath)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "embedmanifest:", err)
	os.Exit(1)
}

type peSection struct {
	headerOffset     int
	name             string
	virtualSize      uint32
	virtualAddress   uint32
	sizeOfRawData    uint32
	pointerToRawData uint32
	characteristics  uint32
}

type peLayout struct {
	coffOffset           int
	optionalOffset       int
	sectionTableOffset   int
	numberOfSections     int
	sizeOfOptionalHeader int
	machine              uint16
	is64                 bool
	sectionAlignment     uint32
	fileAlignment        uint32
	sizeOfImage          uint32
	sizeOfHeaders        uint32
	numberOfRvaAndSizes  uint32
	dataDirectoryOffset  int
	sections             []peSection
}

func (l *peLayout) hasResources() bool {
	for _, section := range l.sections {
		if section.name == ".rsrc" {
			return true
		}
	}
	return false
}

func parsePE(data []byte) (*peLayout, error) {
	if len(data) < 0x40 {
		return nil, errors.New("file is too small to be a PE executable")
	}
	if binary.LittleEndian.Uint16(data[0:]) != peDOSMagic {
		return nil, errors.New("file does not start with MZ")
	}
	peOffset := int(binary.LittleEndian.Uint32(data[0x3c:]))
	if peOffset < 0 || peOffset+4+coffHeaderSize > len(data) {
		return nil, errors.New("PE header is outside the file")
	}
	if binary.LittleEndian.Uint32(data[peOffset:]) != peSignature {
		return nil, errors.New("file does not have a PE signature")
	}
	layout := &peLayout{
		coffOffset: peOffset + 4,
	}
	layout.machine = binary.LittleEndian.Uint16(data[layout.coffOffset:])
	layout.numberOfSections = int(binary.LittleEndian.Uint16(data[layout.coffOffset+2:]))
	layout.sizeOfOptionalHeader = int(binary.LittleEndian.Uint16(data[layout.coffOffset+16:]))
	layout.optionalOffset = layout.coffOffset + coffHeaderSize
	if layout.optionalOffset+layout.sizeOfOptionalHeader > len(data) {
		return nil, errors.New("optional header is outside the file")
	}
	magic := binary.LittleEndian.Uint16(data[layout.optionalOffset:])
	switch magic {
	case optionalHeaderPE32:
		layout.is64 = false
	case optionalHeaderPE32Plus:
		layout.is64 = true
	default:
		return nil, errors.New("unknown PE optional header")
	}
	minimumOptional := 96
	if layout.is64 {
		minimumOptional = 112
	}
	if layout.sizeOfOptionalHeader < minimumOptional {
		return nil, errors.New("PE optional header is too small")
	}
	layout.sectionAlignment = binary.LittleEndian.Uint32(data[layout.optionalOffset+32:])
	layout.fileAlignment = binary.LittleEndian.Uint32(data[layout.optionalOffset+36:])
	layout.sizeOfImage = binary.LittleEndian.Uint32(data[layout.optionalOffset+56:])
	layout.sizeOfHeaders = binary.LittleEndian.Uint32(data[layout.optionalOffset+60:])
	if layout.is64 {
		layout.numberOfRvaAndSizes = binary.LittleEndian.Uint32(data[layout.optionalOffset+108:])
		layout.dataDirectoryOffset = layout.optionalOffset + 112
	} else {
		layout.numberOfRvaAndSizes = binary.LittleEndian.Uint32(data[layout.optionalOffset+92:])
		layout.dataDirectoryOffset = layout.optionalOffset + 96
	}
	if layout.sectionAlignment == 0 || layout.fileAlignment == 0 {
		return nil, errors.New("PE alignment is zero")
	}
	if layout.numberOfRvaAndSizes > resourceDirectoryIndex {
		if layout.dataDirectoryOffset+(resourceDirectoryIndex+1)*8 > layout.optionalOffset+layout.sizeOfOptionalHeader {
			return nil, errors.New("PE data directories are outside the optional header")
		}
	}
	layout.sectionTableOffset = layout.optionalOffset + layout.sizeOfOptionalHeader
	if layout.sectionTableOffset+layout.numberOfSections*sectionHeaderSize > len(data) {
		return nil, errors.New("PE section table is outside the file")
	}
	layout.sections = make([]peSection, 0, layout.numberOfSections)
	for i := 0; i < layout.numberOfSections; i++ {
		offset := layout.sectionTableOffset + i*sectionHeaderSize
		name := string(bytes.TrimRight(data[offset:offset+8], "\x00"))
		section := peSection{
			headerOffset:     offset,
			name:             name,
			virtualSize:      binary.LittleEndian.Uint32(data[offset+8:]),
			virtualAddress:   binary.LittleEndian.Uint32(data[offset+12:]),
			sizeOfRawData:    binary.LittleEndian.Uint32(data[offset+16:]),
			pointerToRawData: binary.LittleEndian.Uint32(data[offset+20:]),
			characteristics:  binary.LittleEndian.Uint32(data[offset+36:]),
		}
		layout.sections = append(layout.sections, section)
	}
	return layout, nil
}

func alignUp(value, alignment uint32) uint32 {
	if alignment == 0 {
		return value
	}
	return (value + alignment - 1) / alignment * alignment
}

func buildManifestResource(manifest []byte, sectionRVA uint32) []byte {
	const (
		dir1Offset      = 0
		entry1Offset    = 16
		dir2Offset      = 24
		entry2Offset    = 40
		dir3Offset      = 48
		entry3Offset    = 64
		dataEntryOffset = 72
		manifestOffset  = 88
	)
	buf := make([]byte, manifestOffset+len(manifest))
	putDirectory := func(offset int, idEntries uint16) {
		binary.LittleEndian.PutUint16(buf[offset+12:], 0)
		binary.LittleEndian.PutUint16(buf[offset+14:], idEntries)
	}
	putEntry := func(offset int, id uint32, target uint32, directory bool) {
		binary.LittleEndian.PutUint32(buf[offset:], id)
		if directory {
			target |= 0x80000000
		}
		binary.LittleEndian.PutUint32(buf[offset+4:], target)
	}
	putDirectory(dir1Offset, 1)
	putEntry(entry1Offset, rtManifest, dir2Offset, true)
	putDirectory(dir2Offset, 1)
	putEntry(entry2Offset, manifestResourceID, dir3Offset, true)
	putDirectory(dir3Offset, 1)
	putEntry(entry3Offset, manifestLanguage, dataEntryOffset, false)
	binary.LittleEndian.PutUint32(buf[dataEntryOffset:], sectionRVA+manifestOffset)
	binary.LittleEndian.PutUint32(buf[dataEntryOffset+4:], uint32(len(manifest)))
	copy(buf[manifestOffset:], manifest)
	return buf
}

func embedManifest(data, manifest []byte) ([]byte, error) {
	layout, err := parsePE(data)
	if err != nil {
		return nil, err
	}
	if layout.numberOfRvaAndSizes <= resourceDirectoryIndex {
		return nil, errors.New("PE executable has no resource data directory slot")
	}
	if layout.hasResources() || hasResourceDataDirectory(data, layout) {
		return nil, errors.New("PE executable already has resources")
	}
	manifest = bytes.TrimSpace(manifest)
	if len(manifest) == 0 {
		return nil, errors.New("manifest is empty")
	}
	out := append([]byte(nil), data...)

	var maxEnd uint32
	for _, section := range layout.sections {
		end := section.virtualAddress + alignUp(section.virtualSize, layout.sectionAlignment)
		if end > maxEnd {
			maxEnd = end
		}
	}
	if layout.sizeOfImage > maxEnd {
		maxEnd = layout.sizeOfImage
	}
	newRVA := alignUp(maxEnd, layout.sectionAlignment)
	resource := buildManifestResource(manifest, newRVA)
	resourceSize := uint32(len(resource))
	rawSize := alignUp(resourceSize, layout.fileAlignment)

	newSectionTableEnd := layout.sectionTableOffset + (layout.numberOfSections+1)*sectionHeaderSize
	firstRaw := uint32(len(out))
	for _, section := range layout.sections {
		if section.sizeOfRawData > 0 && section.pointerToRawData < firstRaw {
			firstRaw = section.pointerToRawData
		}
	}
	if len(layout.sections) == 0 {
		firstRaw = alignUp(uint32(newSectionTableEnd), layout.fileAlignment)
	}
	if uint32(newSectionTableEnd) > firstRaw {
		shift := alignUp(uint32(newSectionTableEnd)-firstRaw, layout.fileAlignment)
		shifted := make([]byte, 0, len(out)+int(shift))
		shifted = append(shifted, out[:firstRaw]...)
		shifted = append(shifted, make([]byte, shift)...)
		shifted = append(shifted, out[firstRaw:]...)
		out = shifted
		for i := range layout.sections {
			section := &layout.sections[i]
			if section.pointerToRawData >= firstRaw && section.pointerToRawData != 0 {
				section.pointerToRawData += shift
			}
			binary.LittleEndian.PutUint32(out[section.headerOffset+20:], section.pointerToRawData)
			for _, field := range []int{24, 28} {
				pointer := binary.LittleEndian.Uint32(out[section.headerOffset+field:])
				if pointer >= firstRaw && pointer != 0 {
					binary.LittleEndian.PutUint32(out[section.headerOffset+field:], pointer+shift)
				}
			}
		}
		symbolTable := binary.LittleEndian.Uint32(out[layout.coffOffset+8:])
		if symbolTable >= firstRaw && symbolTable != 0 {
			binary.LittleEndian.PutUint32(out[layout.coffOffset+8:], symbolTable+shift)
		}
		if layout.numberOfRvaAndSizes > 4 {
			securityOffset := layout.dataDirectoryOffset + 4*8
			securityPointer := binary.LittleEndian.Uint32(out[securityOffset:])
			if securityPointer >= firstRaw && securityPointer != 0 {
				binary.LittleEndian.PutUint32(out[securityOffset:], securityPointer+shift)
			}
		}
	}
	headersNeeded := alignUp(uint32(newSectionTableEnd), layout.fileAlignment)
	headers := binary.LittleEndian.Uint32(out[layout.optionalOffset+60:])
	if headersNeeded > headers {
		binary.LittleEndian.PutUint32(out[layout.optionalOffset+60:], headersNeeded)
	}

	rawStart := alignUp(uint32(len(out)), layout.fileAlignment)
	for uint32(len(out)) < rawStart {
		out = append(out, 0)
	}
	out = append(out, resource...)
	for uint32(len(out)) < rawStart+rawSize {
		out = append(out, 0)
	}

	newHeaderOffset := layout.sectionTableOffset + layout.numberOfSections*sectionHeaderSize
	copy(out[newHeaderOffset:newHeaderOffset+8], []byte(".rsrc\x00\x00\x00"))
	binary.LittleEndian.PutUint32(out[newHeaderOffset+8:], resourceSize)
	binary.LittleEndian.PutUint32(out[newHeaderOffset+12:], newRVA)
	binary.LittleEndian.PutUint32(out[newHeaderOffset+16:], rawSize)
	binary.LittleEndian.PutUint32(out[newHeaderOffset+20:], rawStart)
	binary.LittleEndian.PutUint32(out[newHeaderOffset+36:], resourceCharacteristics)

	binary.LittleEndian.PutUint16(out[layout.coffOffset+2:], uint16(layout.numberOfSections+1))
	resourceDirectory := layout.dataDirectoryOffset + resourceDirectoryIndex*8
	binary.LittleEndian.PutUint32(out[resourceDirectory:], newRVA)
	binary.LittleEndian.PutUint32(out[resourceDirectory+4:], resourceSize)
	newImageSize := newRVA + alignUp(resourceSize, layout.sectionAlignment)
	if newImageSize < layout.sizeOfImage {
		newImageSize = layout.sizeOfImage
	}
	binary.LittleEndian.PutUint32(out[layout.optionalOffset+56:], newImageSize)
	initializedData := binary.LittleEndian.Uint32(out[layout.optionalOffset+8:])
	binary.LittleEndian.PutUint32(out[layout.optionalOffset+8:], initializedData+rawSize)
	return out, nil
}

func hasResourceDataDirectory(data []byte, layout *peLayout) bool {
	if layout.numberOfRvaAndSizes <= resourceDirectoryIndex {
		return false
	}
	offset := layout.dataDirectoryOffset + resourceDirectoryIndex*8
	if offset+8 > len(data) {
		return false
	}
	return binary.LittleEndian.Uint32(data[offset:]) != 0 || binary.LittleEndian.Uint32(data[offset+4:]) != 0
}

func rvaToOffset(layout *peLayout, data []byte, rva uint32) (int, bool) {
	for _, section := range layout.sections {
		span := section.virtualSize
		if section.sizeOfRawData > span {
			span = section.sizeOfRawData
		}
		if rva >= section.virtualAddress && rva < section.virtualAddress+span {
			offset := int(rva-section.virtualAddress) + int(section.pointerToRawData)
			if offset >= 0 && offset <= len(data) {
				return offset, true
			}
		}
	}
	return 0, false
}

func findResourceEntry(data []byte, layout *peLayout, directoryRVA uint32, id uint32) (value uint32, isDirectory bool, ok bool) {
	offset, found := rvaToOffset(layout, data, directoryRVA)
	if !found || offset+16 > len(data) {
		return 0, false, false
	}
	namedEntries := int(binary.LittleEndian.Uint16(data[offset+12:]))
	idEntries := int(binary.LittleEndian.Uint16(data[offset+14:]))
	entriesOffset := offset + 16
	for i := 0; i < namedEntries+idEntries; i++ {
		entryOffset := entriesOffset + i*8
		if entryOffset+8 > len(data) {
			return 0, false, false
		}
		if i < namedEntries {
			continue
		}
		entryID := binary.LittleEndian.Uint32(data[entryOffset:])
		if entryID != id {
			continue
		}
		entryValue := binary.LittleEndian.Uint32(data[entryOffset+4:])
		return entryValue & 0x7fffffff, entryValue&0x80000000 != 0, true
	}
	return 0, false, false
}

// hasAdministratorManifest reports whether the PE executable has an
// RT_MANIFEST resource asking for requireAdministrator.
func hasAdministratorManifest(data []byte) (bool, error) {
	layout, err := parsePE(data)
	if err != nil {
		return false, err
	}
	if layout.numberOfRvaAndSizes <= resourceDirectoryIndex {
		return false, nil
	}
	directoryOffset := layout.dataDirectoryOffset + resourceDirectoryIndex*8
	if directoryOffset+8 > len(data) {
		return false, nil
	}
	resourceBase := binary.LittleEndian.Uint32(data[directoryOffset:])
	if resourceBase == 0 {
		return false, nil
	}
	typeEntry, isDirectory, ok := findResourceEntry(data, layout, resourceBase, rtManifest)
	if !ok || !isDirectory {
		return false, nil
	}
	nameEntry, isDirectory, ok := findResourceEntry(data, layout, resourceBase+typeEntry, manifestResourceID)
	if !ok || !isDirectory {
		return false, nil
	}
	languageEntry, isDirectory, ok := findResourceEntry(data, layout, resourceBase+nameEntry, manifestLanguage)
	if !ok {
		languageEntry, isDirectory, ok = firstResourceEntry(data, layout, resourceBase+nameEntry)
	}
	if !ok || isDirectory {
		return false, nil
	}
	dataEntryOffset, found := rvaToOffset(layout, data, resourceBase+languageEntry)
	if !found || dataEntryOffset+16 > len(data) {
		return false, nil
	}
	manifestRVA := binary.LittleEndian.Uint32(data[dataEntryOffset:])
	manifestSize := binary.LittleEndian.Uint32(data[dataEntryOffset+4:])
	manifestOffset, found := rvaToOffset(layout, data, manifestRVA)
	if !found {
		return false, nil
	}
	end := manifestOffset + int(manifestSize)
	if manifestSize == 0 || end > len(data) || end < manifestOffset {
		return false, nil
	}
	manifest := data[manifestOffset:end]
	return bytes.Contains(manifest, []byte("requireAdministrator")), nil
}

func firstResourceEntry(data []byte, layout *peLayout, directoryRVA uint32) (uint32, bool, bool) {
	offset, found := rvaToOffset(layout, data, directoryRVA)
	if !found || offset+16 > len(data) {
		return 0, false, false
	}
	namedEntries := int(binary.LittleEndian.Uint16(data[offset+12:]))
	idEntries := int(binary.LittleEndian.Uint16(data[offset+14:]))
	if namedEntries+idEntries == 0 {
		return 0, false, false
	}
	entriesOffset := offset + 16
	entryOffset := entriesOffset + namedEntries*8
	if entryOffset+8 > len(data) {
		return 0, false, false
	}
	entryValue := binary.LittleEndian.Uint32(data[entryOffset+4:])
	return entryValue & 0x7fffffff, entryValue&0x80000000 != 0, true
}
