package manifest

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func syntheticPE(t *testing.T, sectionCount int, sectionAlign, fileAlign uint32) []byte {
	t.Helper()
	const peOffset = 0x40
	const optionalSize = 240
	coff := peOffset + 4
	optional := coff + 20
	sectionTable := optional + optionalSize
	headersEnd := uint32(sectionTable + sectionCount*sectionHeaderSize)
	headers := alignUp(headersEnd, fileAlign)
	firstRaw := headers
	data := make([]byte, firstRaw+uint32(sectionCount)*fileAlign)

	binary.LittleEndian.PutUint16(data[0:], 0x5a4d)
	binary.LittleEndian.PutUint32(data[0x3c:], peOffset)
	binary.LittleEndian.PutUint32(data[peOffset:], 0x00004550)
	binary.LittleEndian.PutUint16(data[coff:], 0x8664)
	binary.LittleEndian.PutUint16(data[coff+2:], uint16(sectionCount))
	binary.LittleEndian.PutUint16(data[coff+16:], optionalSize)
	binary.LittleEndian.PutUint16(data[optional:], 0x20b)
	binary.LittleEndian.PutUint32(data[optional+8:], 0)
	binary.LittleEndian.PutUint32(data[optional+32:], sectionAlign)
	binary.LittleEndian.PutUint32(data[optional+36:], fileAlign)
	binary.LittleEndian.PutUint32(data[optional+56:], alignUp(firstRaw, sectionAlign))
	binary.LittleEndian.PutUint32(data[optional+60:], headers)
	binary.LittleEndian.PutUint32(data[optional+108:], 16)
	for i := 0; i < sectionCount; i++ {
		header := sectionTable + i*sectionHeaderSize
		copy(data[header:header+8], []byte(".text\x00\x00\x00"))
		binary.LittleEndian.PutUint32(data[header+8:], 0x10)
		binary.LittleEndian.PutUint32(data[header+12:], 0x1000+uint32(i)*0x1000)
		binary.LittleEndian.PutUint32(data[header+16:], fileAlign)
		binary.LittleEndian.PutUint32(data[header+20:], firstRaw+uint32(i)*fileAlign)
		binary.LittleEndian.PutUint32(data[header+36:], 0x60000020)
		raw := data[firstRaw+uint32(i)*fileAlign:]
		for j := uint32(0); j < fileAlign; j++ {
			raw[j] = byte(0x41 + i)
		}
	}
	return data
}

func TestEmbedManifestAddsAdministratorResource(t *testing.T) {
	manifestBytes := []byte(`<?xml version="1.0"?><assembly><trustInfo><security><requestedPrivileges><requestedExecutionLevel level="requireAdministrator" uiAccess="false"/></requestedPrivileges></security></trustInfo></assembly>`)
	for _, sectionCount := range []int{1, 4} {
		pe := syntheticPE(t, sectionCount, 0x1000, 0x200)
		before, err := parsePE(pe)
		if err != nil {
			t.Fatalf("sections=%d parse before: %v", sectionCount, err)
		}
		updated, err := Embed(pe, manifestBytes)
		if err != nil {
			t.Fatalf("sections=%d embed: %v", sectionCount, err)
		}
		after, err := parsePE(updated)
		if err != nil {
			t.Fatalf("sections=%d parse after: %v", sectionCount, err)
		}
		if after.numberOfSections != sectionCount+1 {
			t.Fatalf("sections=%d numberOfSections = %d", sectionCount, after.numberOfSections)
		}
		last := after.sections[len(after.sections)-1]
		if last.name != ".rsrc" {
			t.Errorf("sections=%d new section name = %q", sectionCount, last.name)
		}
		if last.characteristics != resourceCharacteristics {
			t.Errorf("sections=%d new section characteristics = %#x", sectionCount, last.characteristics)
		}
		for i := range before.sections {
			oldSection := before.sections[i]
			newSection := after.sections[i]
			oldData := pe[oldSection.pointerToRawData : oldSection.pointerToRawData+oldSection.sizeOfRawData]
			newData := updated[newSection.pointerToRawData : newSection.pointerToRawData+newSection.sizeOfRawData]
			if !bytes.Equal(oldData, newData) {
				t.Errorf("sections=%d existing section %d data changed or moved", sectionCount, i)
			}
		}
		if !bytes.Contains(updated, manifestBytes) {
			t.Errorf("sections=%d manifest bytes are not in the updated file", sectionCount)
		}
		directory := after.dataDirectoryOffset + resourceDirectoryIndex*8
		if binary.LittleEndian.Uint32(updated[directory:]) != last.virtualAddress {
			t.Errorf("sections=%d resource directory RVA = %d, want %d", sectionCount, binary.LittleEndian.Uint32(updated[directory:]), last.virtualAddress)
		}
		if binary.LittleEndian.Uint32(updated[directory+4:]) != last.virtualSize {
			t.Errorf("sections=%d resource directory size = %d, want %d", sectionCount, binary.LittleEndian.Uint32(updated[directory+4:]), last.virtualSize)
		}
		ok, err := HasAdministrator(updated)
		if err != nil {
			t.Fatalf("sections=%d check: %v", sectionCount, err)
		}
		if !ok {
			t.Errorf("sections=%d administrator manifest was not found after embedding", sectionCount)
		}
		if _, err := Embed(updated, manifestBytes); err == nil {
			t.Errorf("sections=%d second embed should refuse an executable that already has resources", sectionCount)
		}
	}
}

func TestHasAdministratorRejectsPlainAndOtherManifests(t *testing.T) {
	plain := syntheticPE(t, 2, 0x1000, 0x200)
	ok, err := HasAdministrator(plain)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("plain executable reported as having an administrator manifest")
	}
	asInvoker := []byte(`<assembly><trustInfo><security><requestedPrivileges><requestedExecutionLevel level="asInvoker" uiAccess="false"/></requestedPrivileges></security></trustInfo></assembly>`)
	updated, err := Embed(plain, asInvoker)
	if err != nil {
		t.Fatal(err)
	}
	ok, err = HasAdministrator(updated)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("asInvoker manifest reported as requireAdministrator")
	}
}

func TestParsePERejectsGarbage(t *testing.T) {
	if _, err := parsePE([]byte("not a pe file")); err == nil {
		t.Fatal("parsePE accepted a short non-PE file")
	}
	garbage := make([]byte, 0x100)
	copy(garbage, "MZ")
	if _, err := parsePE(garbage); err == nil {
		t.Fatal("parsePE accepted a file with a zero PE offset")
	}
}

func TestEmbedManifestRejectsEmptyManifest(t *testing.T) {
	pe := syntheticPE(t, 1, 0x1000, 0x200)
	if _, err := Embed(pe, []byte("   \n")); err == nil {
		t.Fatal("Embed accepted an empty manifest")
	}
}
