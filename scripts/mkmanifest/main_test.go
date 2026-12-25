package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// The .syso objects are committed so that a plain `go build` produces an
// executable that asks for the rights it needs - but a committed object file
// is unreviewable, and one that has drifted from the XML above is worse than
// none: the manifest in the repository would say one thing and the shipped
// binary another. This regenerates them and compares the bytes.
//
// If it fails, run: go run ./scripts/mkmanifest
func TestCommittedSysoMatchesTheManifest(t *testing.T) {
	for _, tc := range []struct{ dir, xml string }{
		{"coderoom-client", clientManifest},
		{"coderoom-server", serverManifest},
	} {
		for _, a := range arches {
			name := filepath.Join("..", "..", "cmd", tc.dir,
				fmt.Sprintf("manifest_windows_%s.syso", a.goarch))
			onDisk, err := os.ReadFile(name)
			if err != nil {
				t.Errorf("%s: %v（跑一次 go run ./scripts/mkmanifest）", name, err)
				continue
			}
			if want := coffManifest(tc.xml, a.machine, a.relType); !bytes.Equal(onDisk, want) {
				t.Errorf("%s 与 main.go 里的清单不一致（跑一次 go run ./scripts/mkmanifest）", name)
			}
		}
	}
}

// What the client asks for is a decision with consequences in both directions,
// so it is pinned rather than left to whoever edits the XML next.
//
// requireAdministrator would make the client refuse to start for a student who
// is not a local administrator - the exam simply could not begin on that
// machine. asInvoker would never elevate, which is where this started.
func TestClientAsksForHighestAvailableAndServerForNothing(t *testing.T) {
	if !bytes.Contains([]byte(clientManifest), []byte(`level="highestAvailable"`)) {
		t.Error("学生端必须请求 highestAvailable：requireAdministrator 会让非管理员学生根本开不了考")
	}
	if !bytes.Contains([]byte(serverManifest), []byte(`level="asInvoker"`)) {
		t.Error("服务端必须是 asInvoker：提权运行会把教师的浏览器也一起提权")
	}
}

// The relocation is the part that cannot be eyeballed: without it the manifest
// sits in the binary with an offset where an RVA should be, which looks like
// success and is not. This walks the object the way the linker does.
func TestResourceTreeResolvesToTheManifest(t *testing.T) {
	for _, a := range arches {
		obj := coffManifest(clientManifest, a.machine, a.relType)

		if got := binary.LittleEndian.Uint16(obj[0:]); got != a.machine {
			t.Errorf("%s: machine = 0x%x, want 0x%x", a.goarch, got, a.machine)
		}
		sect := obj[coffHeaderSize:]
		if name := string(bytes.TrimRight(sect[:8], "\x00")); name != ".rsrc" {
			t.Fatalf("%s: 段名 = %q", a.goarch, name)
		}
		rawSize := binary.LittleEndian.Uint32(sect[16:])
		rawPtr := binary.LittleEndian.Uint32(sect[20:])
		relocPtr := binary.LittleEndian.Uint32(sect[24:])
		if n := binary.LittleEndian.Uint16(sect[32:]); n != 1 {
			t.Errorf("%s: 重定位条数 = %d, want 1", a.goarch, n)
		}
		data := obj[rawPtr : rawPtr+rawSize]

		// Walk type -> name -> language, the three fixed levels.
		off := uint32(0)
		for _, want := range []uint32{rtManifest, manifestID, langNeutral} {
			if n := binary.LittleEndian.Uint16(data[off+14:]); n != 1 {
				t.Fatalf("%s: 目录 @%d 的条目数 = %d", a.goarch, off, n)
			}
			id := binary.LittleEndian.Uint32(data[off+16:])
			if id != want {
				t.Fatalf("%s: 目录 @%d 的 ID = %d, want %d", a.goarch, off, id, want)
			}
			next := binary.LittleEndian.Uint32(data[off+20:])
			last := want == langNeutral
			if isDir := next&subdirFlag != 0; isDir == last {
				t.Fatalf("%s: 目录 @%d 的子目录标志不对", a.goarch, off)
			}
			off = next &^ subdirFlag
		}

		// off now points at IMAGE_RESOURCE_DATA_ENTRY, and the relocation has
		// to name exactly that field.
		if got := binary.LittleEndian.Uint32(obj[relocPtr:]); got != off {
			t.Errorf("%s: 重定位指向 %d，而数据项在 %d —— OffsetToData 不会被改成 RVA",
				a.goarch, got, off)
		}
		if got := binary.LittleEndian.Uint16(obj[relocPtr+8:]); got != a.relType {
			t.Errorf("%s: 重定位类型 = %d, want %d", a.goarch, got, a.relType)
		}

		body := binary.LittleEndian.Uint32(data[off:])
		size := binary.LittleEndian.Uint32(data[off+4:])
		if body+size > rawSize {
			t.Fatalf("%s: 清单落在段外: %d+%d > %d", a.goarch, body, size, rawSize)
		}
		if got := string(data[body : body+size]); got != clientManifest {
			t.Errorf("%s: 数据项指向的不是清单，开头是 %.40q", a.goarch, got)
		}
	}
}
