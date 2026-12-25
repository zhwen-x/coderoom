// Command mkmanifest writes the Windows application manifests into the two
// cmd/ directories as .syso resource objects, which the Go linker picks up
// automatically when building for Windows.
//
// Why a generator and not a committed binary: a .syso is an object file, and
// an object file in a repository is something nobody can read, review or fix.
// This writes one from the XML next to it, so the thing under review is the
// manifest, and `go run ./scripts/mkmanifest` regenerates it on any host -
// which keeps the one-command cross-build from macOS intact. No external tool
// and no new module dependency: the COFF below is about a hundred lines.
//
// What the manifest is for: Windows decides whether a program asks for
// administrator rights by reading RT_MANIFEST out of the executable. The
// client needs those rights - without them 禁用 U 盘 and 断外网 cannot work at
// all - and asking for them in the manifest is the only way the request
// happens at launch, before the student has done anything.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
)

// clientManifest asks for the highest rights this account actually has.
//
// Deliberately not requireAdministrator. In a lab where students log in as
// standard users, requireAdministrator makes the client refuse to start at
// all - the student is asked for a password they do not have, and the exam
// cannot begin. highestAvailable elevates where the account allows it and
// runs unprivileged where it does not, which is exactly the existing
// behaviour: the client says 「无法管控」 and the teacher sees it red on the
// dashboard before the exam rather than after.
//
// supportedOS is declared because declaring a manifest without it silently
// opts the process into compatibility shims that report an older Windows to
// GetVersionEx. Nothing here reads that today, and this keeps it that way.
const clientManifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity type="win32" name="CodeRoom.Client" version="1.0.0.0" processorArchitecture="*"/>
  <description>CodeRoom 学生端</description>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v2">
    <security>
      <requestedPrivileges>
        <requestedExecutionLevel level="highestAvailable" uiAccess="false"/>
      </requestedPrivileges>
    </security>
  </trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application>
      <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
      <supportedOS Id="{1f676c76-80e1-4239-95bb-83d0f6d0da78}"/>
    </application>
  </compatibility>
</assembly>
`

// serverManifest asks for nothing.
//
// The server needs no privileges to do its job: it listens on a high port,
// writes inside its own data directory and judges code in a sandbox. The one
// privileged thing it can do - adding the firewall rule that lets students
// reach it - already elevates itself from 放行防火墙.cmd, once per machine.
//
// Running it elevated all day would also elevate what it launches, and the
// first thing it launches is the teacher's browser: an elevated browser means
// every page the teacher opens runs with administrator rights, and Chrome
// refuses to run that way at all. asInvoker is stated rather than left out so
// that this is a decision on the record and not an omission.
const serverManifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity type="win32" name="CodeRoom.Server" version="1.0.0.0" processorArchitecture="*"/>
  <description>CodeRoom 判题服务端</description>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v2">
    <security>
      <requestedPrivileges>
        <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
      </requestedPrivileges>
    </security>
  </trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application>
      <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
      <supportedOS Id="{1f676c76-80e1-4239-95bb-83d0f6d0da78}"/>
    </application>
  </compatibility>
</assembly>
`

// The architectures the release builds for, with the relocation type each one
// spells "the 32-bit RVA of this symbol".
var arches = []struct {
	goarch  string
	machine uint16
	relType uint16
}{
	{"amd64", 0x8664, 0x0003}, // IMAGE_REL_AMD64_ADDR32NB
	{"386", 0x014c, 0x0007},   // IMAGE_REL_I386_DIR32NB
}

func main() {
	root, err := os.Getwd()
	if err != nil {
		fail(err)
	}
	for _, t := range []struct{ dir, xml string }{
		{"cmd/coderoom-client", clientManifest},
		{"cmd/coderoom-server", serverManifest},
	} {
		for _, a := range arches {
			name := filepath.Join(root, t.dir,
				fmt.Sprintf("manifest_windows_%s.syso", a.goarch))
			if err := os.WriteFile(name, coffManifest(t.xml, a.machine, a.relType), 0o644); err != nil {
				fail(err)
			}
			fmt.Println("  写入", name)
		}
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "mkmanifest:", err)
	os.Exit(1)
}

// Resource-tree constants. The three levels are fixed by the format: type,
// then name, then language.
const (
	rtManifest     = 24 // RT_MANIFEST
	manifestID     = 1  // CREATEPROCESS_MANIFEST_RESOURCE_ID
	langNeutral    = 0
	dirSize        = 16 // IMAGE_RESOURCE_DIRECTORY
	dirEntrySize   = 8  // IMAGE_RESOURCE_DIRECTORY_ENTRY
	dataEntrySize  = 16 // IMAGE_RESOURCE_DATA_ENTRY
	subdirFlag     = 0x80000000
	coffHeaderSize = 20
	sectHeaderSize = 40
	symbolSize     = 18
	relocSize      = 10
)

// coffManifest builds a one-section COFF object holding the manifest as
// RT_MANIFEST, laid out as:
//
//	COFF header | .rsrc header | .rsrc data | relocation | symbol | strings
//
// The one subtlety is the relocation. IMAGE_RESOURCE_DATA_ENTRY.OffsetToData
// has to be an address relative to the image base, which an object file cannot
// know - so the field is written as an offset within the section and a
// relocation against the .rsrc symbol tells the linker to turn it into an RVA.
// Without it the manifest is present in the binary but unreachable, which
// looks exactly like success.
func coffManifest(xml string, machine, relType uint16) []byte {
	data := []byte(xml)

	// Offsets inside the section.
	const (
		dir0 = 0
		dir1 = dir0 + dirSize + dirEntrySize
		dir2 = dir1 + dirSize + dirEntrySize
		dEnt = dir2 + dirSize + dirEntrySize
		body = dEnt + dataEntrySize
	)
	sect := &bytes.Buffer{}
	writeDir := func(id, offset uint32) {
		// Characteristics, TimeDateStamp, Major, Minor, named, ids.
		binary.Write(sect, binary.LittleEndian, uint32(0))
		binary.Write(sect, binary.LittleEndian, uint32(0))
		binary.Write(sect, binary.LittleEndian, uint16(0))
		binary.Write(sect, binary.LittleEndian, uint16(0))
		binary.Write(sect, binary.LittleEndian, uint16(0)) // named entries
		binary.Write(sect, binary.LittleEndian, uint16(1)) // id entries
		binary.Write(sect, binary.LittleEndian, id)
		binary.Write(sect, binary.LittleEndian, offset)
	}
	writeDir(rtManifest, subdirFlag|dir1)
	writeDir(manifestID, subdirFlag|dir2)
	writeDir(langNeutral, dEnt)

	// IMAGE_RESOURCE_DATA_ENTRY: the offset below is what the relocation
	// turns into an RVA.
	binary.Write(sect, binary.LittleEndian, uint32(body))
	binary.Write(sect, binary.LittleEndian, uint32(len(data)))
	binary.Write(sect, binary.LittleEndian, uint32(0)) // CodePage
	binary.Write(sect, binary.LittleEndian, uint32(0)) // Reserved
	sect.Write(data)
	for sect.Len()%4 != 0 {
		sect.WriteByte(0)
	}
	sectData := sect.Bytes()

	ptrRaw := uint32(coffHeaderSize + sectHeaderSize)
	ptrReloc := ptrRaw + uint32(len(sectData))
	ptrSym := ptrReloc + relocSize

	out := &bytes.Buffer{}
	// COFF header.
	binary.Write(out, binary.LittleEndian, machine)
	binary.Write(out, binary.LittleEndian, uint16(1)) // one section
	binary.Write(out, binary.LittleEndian, uint32(0)) // TimeDateStamp: keep builds reproducible
	binary.Write(out, binary.LittleEndian, ptrSym)
	binary.Write(out, binary.LittleEndian, uint32(1)) // one symbol
	binary.Write(out, binary.LittleEndian, uint16(0)) // no optional header
	binary.Write(out, binary.LittleEndian, uint16(0)) // Characteristics

	// Section header.
	out.Write([]byte(".rsrc\x00\x00\x00"))
	binary.Write(out, binary.LittleEndian, uint32(0)) // VirtualSize
	binary.Write(out, binary.LittleEndian, uint32(0)) // VirtualAddress
	binary.Write(out, binary.LittleEndian, uint32(len(sectData)))
	binary.Write(out, binary.LittleEndian, ptrRaw)
	binary.Write(out, binary.LittleEndian, ptrReloc)
	binary.Write(out, binary.LittleEndian, uint32(0)) // line numbers
	binary.Write(out, binary.LittleEndian, uint16(1)) // one relocation
	binary.Write(out, binary.LittleEndian, uint16(0))
	// IMAGE_SCN_CNT_INITIALIZED_DATA | IMAGE_SCN_MEM_READ
	binary.Write(out, binary.LittleEndian, uint32(0x40000040))

	out.Write(sectData)

	// Relocation: patch OffsetToData into an RVA of .rsrc + offset.
	binary.Write(out, binary.LittleEndian, uint32(dEnt))
	binary.Write(out, binary.LittleEndian, uint32(0)) // symbol index 0
	binary.Write(out, binary.LittleEndian, relType)

	// One static symbol naming the section.
	out.Write([]byte(".rsrc\x00\x00\x00"))
	binary.Write(out, binary.LittleEndian, uint32(0)) // Value
	binary.Write(out, binary.LittleEndian, int16(1))  // SectionNumber
	binary.Write(out, binary.LittleEndian, uint16(0)) // Type
	out.WriteByte(3)                                  // IMAGE_SYM_CLASS_STATIC
	out.WriteByte(0)                                  // no aux symbols

	// String table: a length of 4 means "empty".
	binary.Write(out, binary.LittleEndian, uint32(4))
	return out.Bytes()
}
