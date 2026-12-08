package taglib

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	dsd64Rate   = 2822400
	dsdSilence  = 0x69 // an idle pattern, since dsd has no zero sample
	dsfBlockLen = 4096
)

func TestReadDSD(t *testing.T) {
	t.Parallel()

	tag := id3v24(map[string]string{"TIT2": "dsd title", "TPE1": "dsd artist", "TALB": "dsd album"})
	tests := []struct {
		name      string
		file      []byte
		container string
	}{
		{"song.dsf", dsf(dsd64Rate, tag), "dsf"},
		{"song.dff", dff(dsd64Rate, tag), "dff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), tt.name)
			if err := os.WriteFile(path, tt.file, 0o600); err != nil {
				t.Fatal(err)
			}

			var r Reader
			if !r.CanRead(path) {
				t.Fatalf("can't read %q", tt.name)
			}
			props, tags, err := r.Read(path)
			if err != nil {
				t.Fatalf("read: %v", err)
			}

			if props.Codec != "dsd" || props.Container != tt.container {
				t.Errorf("codec/container: got %q/%q want dsd/%q", props.Codec, props.Container, tt.container)
			}
			if props.SampleRate != dsd64Rate || props.BitDepth != 1 || props.Channels != 2 {
				t.Errorf("format: got %d Hz %d bit %d ch, want %d Hz 1 bit 2 ch", props.SampleRate, props.BitDepth, props.Channels, dsd64Rate)
			}
			if props.Length.Round(time.Second) != time.Second {
				t.Errorf("length: got %v want 1s", props.Length)
			}
			if props.Bitrate < 5600 || props.Bitrate > 5700 {
				t.Errorf("bitrate: got %d want ~5645", props.Bitrate)
			}
			for k, want := range map[string]string{"TITLE": "dsd title", "ARTIST": "dsd artist", "ALBUM": "dsd album"} {
				if got := tags[k]; len(got) != 1 || got[0] != want {
					t.Errorf("tag %s: got %q want %q", k, got, want)
				}
			}
		})
	}
}

// dsf builds a one second stereo dsf: little endian chunks, data in per channel blocks, an id3v2 tag at the end
func dsf(rate uint32, tag []byte) []byte {
	const channels = 2
	samples := uint64(rate) // per channel
	blocks := (samples/8 + dsfBlockLen - 1) / dsfBlockLen
	data := bytes.Repeat([]byte{dsdSilence}, int(blocks*dsfBlockLen*channels))

	const headerLen = 28 + 52 + 12
	total := uint64(headerLen + len(data) + len(tag))

	var b bytes.Buffer
	le := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("DSD ")
	le(uint64(28))
	le(total)
	le(uint64(headerLen + len(data))) // metadata pointer
	b.WriteString("fmt ")
	le(uint64(52))
	le(uint32(1))        // format version
	le(uint32(0))        // dsd raw
	le(uint32(2))        // stereo
	le(uint32(channels)) // channel count
	le(rate)
	le(uint32(1)) // bits per sample, lsb first
	le(samples)
	le(uint32(dsfBlockLen))
	le(uint32(0))
	b.WriteString("data")
	le(uint64(12 + len(data)))
	b.Write(data)
	b.Write(tag)
	return b.Bytes()
}

// dff builds a one second stereo uncompressed dsdiff: big endian chunks in a FRM8 form, an id3v2 tag in an "ID3 " chunk
func dff(rate uint32, tag []byte) []byte {
	const channels = 2
	data := bytes.Repeat([]byte{dsdSilence}, int(rate/8*channels))

	chunk := func(id string, body []byte) []byte {
		var b bytes.Buffer
		b.WriteString(id)
		_ = binary.Write(&b, binary.BigEndian, uint64(len(body)))
		b.Write(body)
		if len(body)%2 == 1 {
			b.WriteByte(0)
		}
		return b.Bytes()
	}
	be := func(vs ...any) []byte {
		var b bytes.Buffer
		for _, v := range vs {
			_ = binary.Write(&b, binary.BigEndian, v)
		}
		return b.Bytes()
	}

	cmprName := "not compressed"
	prop := bytes.Join([][]byte{
		[]byte("SND "),
		chunk("FS  ", be(rate)),
		chunk("CHNL", append(be(uint16(channels)), "SLFTSRGT"...)),
		chunk("CMPR", append(append([]byte("DSD "), byte(len(cmprName))), cmprName...)),
	}, nil)
	form := bytes.Join([][]byte{
		[]byte("DSD "),
		chunk("FVER", be(uint32(0x01050000))),
		chunk("PROP", prop),
		chunk("DSD ", data),
		chunk("ID3 ", tag),
	}, nil)
	return chunk("FRM8", form)
}

// id3v24 builds an id3v2.4 tag of utf-8 text frames
func id3v24(frames map[string]string) []byte {
	syncsafe := func(n int) []byte {
		return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
	}
	var body bytes.Buffer
	for id, text := range frames {
		payload := append([]byte{3}, text...) // utf-8
		body.WriteString(id)
		body.Write(syncsafe(len(payload)))
		body.Write([]byte{0, 0})
		body.Write(payload)
	}
	var b bytes.Buffer
	b.WriteString("ID3")
	b.Write([]byte{4, 0, 0})
	b.Write(syncsafe(body.Len()))
	b.Write(body.Bytes())
	return b.Bytes()
}
