package fmp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	videoTimescale  = 90000
	maxVideoPacket  = 2 * 1024 * 1024
	maxAudioPacket  = 128 * 1024
	aacFrameSamples = 1024
)

var (
	identityMatrix = func() []byte {
		b := make([]byte, 36)
		vals := []uint32{65536, 0, 0, 0, 65536, 0, 0, 0, 1 << 30}
		for i, v := range vals {
			binary.BigEndian.PutUint32(b[i*4:], v)
		}
		return b
	}()
	aacSampleRates = []uint32{
		96000, 88200, 64000, 48000, 44100, 32000, 24000,
		22050, 16000, 12000, 11025, 8000, 7350,
	}
)

func box(kind string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], kind)
	copy(out[8:], payload)
	return out
}

func fullBox(kind string, version byte, flags uint32, payload []byte) []byte {
	body := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(body[0:4], (uint32(version)<<24)|(flags&0x00ffffff))
	copy(body[4:], payload)
	return box(kind, body)
}

func appendU16(b []byte, v uint16) []byte { return binary.BigEndian.AppendUint16(b, v) }
func appendU32(b []byte, v uint32) []byte { return binary.BigEndian.AppendUint32(b, v) }
func appendU64(b []byte, v uint64) []byte { return binary.BigEndian.AppendUint64(b, v) }

// InitVideo builds the fMP4 ftyp+moov initialization segment for H.264 MSE playback.
func InitVideo(width, height uint32, sps, pps []byte) []byte {
	avcc := make([]byte, 0, 11+len(sps)+len(pps))
	avcc = append(avcc, 1, sps[1], sps[2], sps[3], 0xff, 0xe1)
	avcc = appendU16(avcc, uint16(len(sps)))
	avcc = append(avcc, sps...)
	avcc = append(avcc, 1)
	avcc = appendU16(avcc, uint16(len(pps)))
	avcc = append(avcc, pps...)

	visual := make([]byte, 0, 78)
	visual = append(visual, make([]byte, 6)...)
	visual = appendU16(visual, 1)
	visual = append(visual, make([]byte, 16)...)
	visual = appendU16(visual, uint16(width))
	visual = appendU16(visual, uint16(height))
	visual = appendU32(visual, 72<<16)
	visual = appendU32(visual, 72<<16)
	visual = append(visual, make([]byte, 4)...)
	visual = appendU16(visual, 1)
	visual = append(visual, make([]byte, 32)...)
	visual = appendU16(visual, 24)
	visual = appendU16(visual, 0xffff)

	sample := box("avc1", append(visual, box("avcC", avcc)...))

	stsdPayload := appendU32(nil, 1)
	stsdPayload = append(stsdPayload, sample...)
	stbl := box("stbl", bytes.Join([][]byte{
		fullBox("stsd", 0, 0, stsdPayload),
		fullBox("stts", 0, 0, make([]byte, 4)),
		fullBox("stsc", 0, 0, make([]byte, 4)),
		fullBox("stsz", 0, 0, make([]byte, 8)),
		fullBox("stco", 0, 0, make([]byte, 4)),
	}, nil))

	drefPayload := appendU32(nil, 1)
	drefPayload = append(drefPayload, fullBox("url ", 0, 1, nil)...)
	dinf := box("dinf", fullBox("dref", 0, 0, drefPayload))
	minf := box("minf", bytes.Join([][]byte{
		fullBox("vmhd", 0, 1, make([]byte, 8)),
		dinf,
		stbl,
	}, nil))

	mdhdPayload := make([]byte, 0, 20)
	mdhdPayload = appendU32(mdhdPayload, 0)
	mdhdPayload = appendU32(mdhdPayload, 0)
	mdhdPayload = appendU32(mdhdPayload, videoTimescale)
	mdhdPayload = appendU32(mdhdPayload, 0)
	mdhdPayload = appendU16(mdhdPayload, 0x55C4)
	mdhdPayload = appendU16(mdhdPayload, 0)

	hdlrPayload := make([]byte, 0, 33)
	hdlrPayload = appendU32(hdlrPayload, 0)
	hdlrPayload = append(hdlrPayload, []byte("vide")...)
	hdlrPayload = append(hdlrPayload, make([]byte, 12)...)
	hdlrPayload = append(hdlrPayload, []byte("VideoHandler\x00")...)

	mdia := box("mdia", bytes.Join([][]byte{
		fullBox("mdhd", 0, 0, mdhdPayload),
		fullBox("hdlr", 0, 0, hdlrPayload),
		minf,
	}, nil))

	tkhdPayload := make([]byte, 0, 80)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = appendU32(tkhdPayload, 1)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = append(tkhdPayload, make([]byte, 16)...)
	tkhdPayload = append(tkhdPayload, identityMatrix...)
	tkhdPayload = appendU32(tkhdPayload, width<<16)
	tkhdPayload = appendU32(tkhdPayload, height<<16)
	tkhd := fullBox("tkhd", 0, 7, tkhdPayload)

	mvhdPayload := make([]byte, 0, 96)
	mvhdPayload = appendU32(mvhdPayload, 0)
	mvhdPayload = appendU32(mvhdPayload, 0)
	mvhdPayload = appendU32(mvhdPayload, 1000)
	mvhdPayload = appendU32(mvhdPayload, 0)
	mvhdPayload = appendU32(mvhdPayload, 65536)
	mvhdPayload = appendU16(mvhdPayload, 256)
	mvhdPayload = append(mvhdPayload, make([]byte, 10)...)
	mvhdPayload = append(mvhdPayload, identityMatrix...)
	mvhdPayload = append(mvhdPayload, make([]byte, 24)...)
	mvhdPayload = appendU32(mvhdPayload, 2)
	mvhd := fullBox("mvhd", 0, 0, mvhdPayload)

	trexPayload := make([]byte, 0, 20)
	trexPayload = appendU32(trexPayload, 1)
	trexPayload = appendU32(trexPayload, 1)
	trexPayload = appendU32(trexPayload, 0)
	trexPayload = appendU32(trexPayload, 0)
	trexPayload = appendU32(trexPayload, 0)
	mvex := box("mvex", fullBox("trex", 0, 0, trexPayload))

	ftyp := box("ftyp", []byte("iso6\x00\x00\x00\x01iso6isomavc1mp41"))
	moov := box("moov", bytes.Join([][]byte{mvhd, box("trak", append(tkhd, mdia...)), mvex}, nil))
	return append(ftyp, moov...)
}

// VideoFragment wraps one H.264 access unit (AVCC length-prefixed NALUs) into moof+mdat.
func VideoFragment(sequence uint32, timestamp uint64, duration uint32, sample []byte, key bool) []byte {
	sampleFlags := uint32(0x01010000)
	if key {
		sampleFlags = 0x02000000
	}
	mfhd := fullBox("mfhd", 0, 0, appendU32(nil, sequence))
	tfhd := fullBox("tfhd", 0, 0x020000, appendU32(nil, 1))
	tfdt := fullBox("tfdt", 1, 0, appendU64(nil, timestamp))
	trafPrefix := append(tfhd, tfdt...)
	offset := int32(8 + len(mfhd) + 8 + len(trafPrefix) + 32 + 8)

	trunPayload := make([]byte, 0, 20)
	trunPayload = appendU32(trunPayload, 1)
	trunPayload = appendU32(trunPayload, uint32(offset))
	trunPayload = appendU32(trunPayload, duration)
	trunPayload = appendU32(trunPayload, uint32(len(sample)))
	trunPayload = appendU32(trunPayload, sampleFlags)
	trun := fullBox("trun", 0, 0x0701, trunPayload)

	moof := box("moof", append(mfhd, box("traf", append(trafPrefix, trun...))...))
	mdat := box("mdat", sample)
	return append(moof, mdat...)
}

// splitAnnexB splits an Annex-B H.264 byte stream on 00 00 01 or 00 00 00 01 start codes.
func splitAnnexB(data []byte) ([][]byte, error) {
	var units [][]byte
	n := len(data)
	i := 0
	// Find first start code
	first := -1
	for i+2 < n {
		if data[i] == 0 && data[i+1] == 0 {
			if data[i+2] == 1 {
				first = i
				break
			}
			if i+3 < n && data[i+2] == 0 && data[i+3] == 1 {
				first = i
				break
			}
		}
		i++
	}
	if first < 0 {
		return nil, errors.New("no Annex-B start code")
	}
	// Leading bytes before first start code must be zeros only.
	for j := 0; j < first; j++ {
		if data[j] != 0 {
			return nil, errors.New("unexpected bytes before Annex-B start code")
		}
	}
	pos := first
	for pos < n {
		scLen := 3
		if pos+3 < n && data[pos+2] == 0 && data[pos+3] == 1 {
			scLen = 4
		}
		start := pos + scLen
		next := n
		for k := start; k+2 < n; k++ {
			if data[k] == 0 && data[k+1] == 0 {
				if data[k+2] == 1 {
					next = k
					break
				}
				if k+3 < n && data[k+2] == 0 && data[k+3] == 1 {
					next = k
					break
				}
			}
		}
		if start < next {
			units = append(units, data[start:next])
		}
		pos = next
	}
	return units, nil
}

func readExactDeadline(conn net.Conn, buf []byte, allowed func() bool, firstDeadline time.Time, hasFirst bool) error {
	off := 0
	for off < len(buf) {
		if !allowed() {
			return io.EOF
		}
		if !hasFirst && !firstDeadline.IsZero() && time.Now().After(firstDeadline) {
			return errors.New("等待手机首帧超时")
		}
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, err := conn.Read(buf[off:])
		if n > 0 {
			off += n
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return err
		}
	}
	return nil
}

// StreamVideoMP4 reads scrcpy v4 framed H.264 packets from conn and calls emit with fMP4 chunks.
func StreamVideoMP4(conn net.Conn, fps int, allowed func() bool, emit func([]byte) error) error {
	if fps <= 0 {
		fps = 24
	}
	frameDur := uint32(videoTimescale / fps)
	if frameDur == 0 {
		frameDur = 1
	}
	deadline := time.Now().Add(20 * time.Second)
	var (
		seq          uint32
		width        uint32
		height       uint32
		sps, pps     []byte
		cfgW, cfgH   uint32
		cfgSPS       []byte
		cfgPPS       []byte
	)

	codec := make([]byte, 4)
	if err := readExactDeadline(conn, codec, allowed, deadline, false); err != nil {
		return err
	}
	if string(codec) != "h264" {
		return fmt.Errorf("手机未返回 H.264 画面 (got %q)", string(codec))
	}

	hdr := make([]byte, 12)
	for allowed() {
		if err := readExactDeadline(conn, hdr, allowed, deadline, seq > 0); err != nil {
			if errors.Is(err, io.EOF) || seq > 0 {
				return nil
			}
			return err
		}
		flags := binary.BigEndian.Uint64(hdr[0:8])
		count := binary.BigEndian.Uint32(hdr[8:12])
		if (flags & (1 << 63)) != 0 {
			w := uint32(flags & 0xffffffff)
			h := count
			if w < 16 || w > 4096 || h < 16 || h > 4096 {
				return errors.New("手机视频尺寸无效")
			}
			if w != width || h != height {
				width, height = w, h
				sps, pps = nil, nil
				cfgW, cfgH, cfgSPS, cfgPPS = 0, 0, nil, nil
			}
			continue
		}
		if count == 0 || count > maxVideoPacket {
			return errors.New("手机视频分片尺寸无效")
		}
		payload := make([]byte, count)
		if err := readExactDeadline(conn, payload, allowed, deadline, seq > 0); err != nil {
			if errors.Is(err, io.EOF) || seq > 0 {
				return nil
			}
			return err
		}
		units, err := splitAnnexB(payload)
		if err != nil {
			if seq > 0 {
				return nil
			}
			return err
		}
		var sample bytes.Buffer
		containsPic := false
		key := (flags & (1 << 61)) != 0
		for _, u := range units {
			if len(u) == 0 {
				continue
			}
			opcode := u[0] & 31
			switch opcode {
			case 7:
				sps = append([]byte(nil), u...)
			case 8:
				pps = append([]byte(nil), u...)
			default:
				if opcode == 5 {
					key = true
				}
				if opcode >= 1 && opcode <= 5 {
					containsPic = true
				}
				var lenBuf [4]byte
				binary.BigEndian.PutUint32(lenBuf[:], uint32(len(u)))
				sample.Write(lenBuf[:])
				sample.Write(u)
			}
		}
		if !containsPic || width == 0 || height == 0 || len(sps) < 4 || len(pps) == 0 {
			continue
		}
		var prefix []byte
		if cfgW != width || cfgH != height || !bytes.Equal(cfgSPS, sps) || !bytes.Equal(cfgPPS, pps) {
			if !key || len(sps) > 65535 || len(pps) > 65535 {
				continue
			}
			cfgW, cfgH = width, height
			cfgSPS = append([]byte(nil), sps...)
			cfgPPS = append([]byte(nil), pps...)
			prefix = InitVideo(width, height, sps, pps)
		}
		ts := uint64(seq) * uint64(frameDur)
		seq++
		frag := VideoFragment(seq, ts, frameDur, sample.Bytes(), key)
		if len(prefix) > 0 {
			frag = append(prefix, frag...)
		}
		if err := emit(frag); err != nil {
			return nil
		}
	}
	return nil
}

// ParseAACConfig extracts sample rate and channel count from AudioSpecificConfig bytes.
func ParseAACConfig(asc []byte) (uint32, uint16, error) {
	if len(asc) < 2 || len(asc) > 16 {
		return 0, 0, errors.New("手机音频配置无效")
	}
	freqIdx := int(((asc[0] & 0x07) << 1) | ((asc[1] >> 7) & 0x01))
	channels := uint16((asc[1] >> 3) & 0x0F)
	if freqIdx >= len(aacSampleRates) || channels < 1 || channels > 8 {
		return 0, 0, errors.New("手机音频采样率或声道数不受支持")
	}
	return aacSampleRates[freqIdx], channels, nil
}

func descr(tag byte, payload []byte) []byte {
	out := make([]byte, 2+len(payload))
	out[0] = tag
	out[1] = byte(len(payload))
	copy(out[2:], payload)
	return out
}

// InitAudio builds the fMP4 ftyp+moov initialization segment for AAC-LC MSE playback.
func InitAudio(asc []byte, sampleRate uint32, channels uint16) []byte {
	decCfg := make([]byte, 0, 15+len(asc))
	decCfg = append(decCfg, 0x40, 0x15, 0x00, 0x00, 0x00)
	decCfg = appendU32(decCfg, 128000)
	decCfg = appendU32(decCfg, 64000)
	decCfg = append(decCfg, descr(0x05, asc)...)

	esBody := make([]byte, 0, 32+len(asc))
	esBody = appendU16(esBody, 1)
	esBody = append(esBody, 0)
	esBody = append(esBody, descr(0x04, decCfg)...)
	esBody = append(esBody, descr(0x06, []byte{0x02})...)
	esds := fullBox("esds", 0, 0, descr(0x03, esBody))

	mp4aBody := make([]byte, 0, 28+len(esds))
	mp4aBody = append(mp4aBody, make([]byte, 6)...)
	mp4aBody = appendU16(mp4aBody, 1)
	mp4aBody = append(mp4aBody, make([]byte, 8)...)
	mp4aBody = appendU16(mp4aBody, channels)
	mp4aBody = appendU16(mp4aBody, 16)
	mp4aBody = appendU16(mp4aBody, 0)
	mp4aBody = appendU16(mp4aBody, 0)
	mp4aBody = appendU32(mp4aBody, sampleRate<<16)
	mp4aBody = append(mp4aBody, esds...)
	mp4a := box("mp4a", mp4aBody)

	stsdPayload := appendU32(nil, 1)
	stsdPayload = append(stsdPayload, mp4a...)
	stbl := box("stbl", bytes.Join([][]byte{
		fullBox("stsd", 0, 0, stsdPayload),
		fullBox("stts", 0, 0, make([]byte, 4)),
		fullBox("stsc", 0, 0, make([]byte, 4)),
		fullBox("stsz", 0, 0, make([]byte, 8)),
		fullBox("stco", 0, 0, make([]byte, 4)),
	}, nil))

	drefPayload := appendU32(nil, 1)
	drefPayload = append(drefPayload, fullBox("url ", 0, 1, nil)...)
	dinf := box("dinf", fullBox("dref", 0, 0, drefPayload))
	minf := box("minf", bytes.Join([][]byte{
		fullBox("smhd", 0, 0, make([]byte, 4)),
		dinf,
		stbl,
	}, nil))

	mdhdPayload := make([]byte, 0, 20)
	mdhdPayload = appendU32(mdhdPayload, 0)
	mdhdPayload = appendU32(mdhdPayload, 0)
	mdhdPayload = appendU32(mdhdPayload, sampleRate)
	mdhdPayload = appendU32(mdhdPayload, 0)
	mdhdPayload = appendU16(mdhdPayload, 0x55C4)
	mdhdPayload = appendU16(mdhdPayload, 0)

	hdlrPayload := make([]byte, 0, 33)
	hdlrPayload = appendU32(hdlrPayload, 0)
	hdlrPayload = append(hdlrPayload, []byte("soun")...)
	hdlrPayload = append(hdlrPayload, make([]byte, 12)...)
	hdlrPayload = append(hdlrPayload, []byte("SoundHandler\x00")...)

	mdia := box("mdia", bytes.Join([][]byte{
		fullBox("mdhd", 0, 0, mdhdPayload),
		fullBox("hdlr", 0, 0, hdlrPayload),
		minf,
	}, nil))

	tkhdPayload := make([]byte, 0, 80)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = appendU32(tkhdPayload, 1)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = append(tkhdPayload, make([]byte, 12)...)
	tkhdPayload = appendU16(tkhdPayload, 0x0100)
	tkhdPayload = appendU16(tkhdPayload, 0)
	tkhdPayload = append(tkhdPayload, identityMatrix...)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhdPayload = appendU32(tkhdPayload, 0)
	tkhd := fullBox("tkhd", 0, 7, tkhdPayload)

	mvhdPayload := make([]byte, 0, 96)
	mvhdPayload = appendU32(mvhdPayload, 0)
	mvhdPayload = appendU32(mvhdPayload, 0)
	mvhdPayload = appendU32(mvhdPayload, 1000)
	mvhdPayload = appendU32(mvhdPayload, 0)
	mvhdPayload = appendU32(mvhdPayload, 65536)
	mvhdPayload = appendU16(mvhdPayload, 256)
	mvhdPayload = append(mvhdPayload, make([]byte, 10)...)
	mvhdPayload = append(mvhdPayload, identityMatrix...)
	mvhdPayload = append(mvhdPayload, make([]byte, 24)...)
	mvhdPayload = appendU32(mvhdPayload, 2)
	mvhd := fullBox("mvhd", 0, 0, mvhdPayload)

	trexPayload := make([]byte, 0, 20)
	trexPayload = appendU32(trexPayload, 1)
	trexPayload = appendU32(trexPayload, 1)
	trexPayload = appendU32(trexPayload, aacFrameSamples)
	trexPayload = appendU32(trexPayload, 0)
	trexPayload = appendU32(trexPayload, 0x02000000)
	mvex := box("mvex", fullBox("trex", 0, 0, trexPayload))

	ftyp := box("ftyp", []byte("iso6\x00\x00\x00\x01iso6isommp41"))
	moov := box("moov", bytes.Join([][]byte{mvhd, box("trak", append(tkhd, mdia...)), mvex}, nil))
	return append(ftyp, moov...)
}

// AudioFragment wraps batched AAC-LC frames into moof+mdat.
func AudioFragment(sequence uint32, timestamp uint64, frames [][]byte) []byte {
	mfhd := fullBox("mfhd", 0, 0, appendU32(nil, sequence))
	tfhd := fullBox("tfhd", 0, 0x020000, appendU32(nil, 1))
	tfdt := fullBox("tfdt", 1, 0, appendU64(nil, timestamp))
	trafPrefix := append(tfhd, tfdt...)
	trunLen := 20 + 8*len(frames)
	offset := int32(8 + len(mfhd) + 8 + len(trafPrefix) + trunLen + 8)

	trunPayload := make([]byte, 0, 8+8*len(frames))
	trunPayload = appendU32(trunPayload, uint32(len(frames)))
	trunPayload = appendU32(trunPayload, uint32(offset))
	var mdat bytes.Buffer
	for _, f := range frames {
		trunPayload = appendU32(trunPayload, aacFrameSamples)
		trunPayload = appendU32(trunPayload, uint32(len(f)))
		mdat.Write(f)
	}
	trun := fullBox("trun", 0, 0x0301, trunPayload)
	moof := box("moof", append(mfhd, box("traf", append(trafPrefix, trun...))...))
	return append(moof, box("mdat", mdat.Bytes())...)
}

// StreamAudioMP4 reads scrcpy v4 framed AAC-LC packets and emits fMP4 chunks.
func StreamAudioMP4(conn net.Conn, allowed func() bool, emit func([]byte) error) error {
	deadline := time.Now().Add(15 * time.Second)
	var (
		seq        uint32
		timestamp  uint64
		asc        []byte
		initBytes  []byte
		headerSent bool
		pending    [][]byte
	)

	codec := make([]byte, 4)
	if err := readExactDeadline(conn, codec, allowed, deadline, false); err != nil {
		return err
	}
	if !bytes.Equal(codec, []byte{0x00, 'a', 'a', 'c'}) {
		return errors.New("手机未返回 AAC 麦克风音频")
	}

	hdr := make([]byte, 12)
	for allowed() {
		if err := readExactDeadline(conn, hdr, allowed, deadline, seq > 0); err != nil {
			if errors.Is(err, io.EOF) || seq > 0 {
				return nil
			}
			return err
		}
		flags := binary.BigEndian.Uint64(hdr[0:8])
		count := binary.BigEndian.Uint32(hdr[8:12])
		if count == 0 || count > maxAudioPacket {
			return errors.New("手机音频分片尺寸无效")
		}
		payload := make([]byte, count)
		if err := readExactDeadline(conn, payload, allowed, deadline, seq > 0); err != nil {
			if errors.Is(err, io.EOF) || seq > 0 {
				return nil
			}
			return err
		}
		if (flags & (1 << 62)) != 0 {
			sr, ch, err := ParseAACConfig(payload)
			if err != nil {
				return err
			}
			if !bytes.Equal(payload, asc) {
				asc = append([]byte(nil), payload...)
				headerSent = false
				initBytes = InitAudio(asc, sr, ch)
			}
			continue
		}
		if len(asc) == 0 {
			continue
		}
		pending = append(pending, payload)
		target := 4
		if seq == 0 {
			target = 1
		}
		if len(pending) < target {
			continue
		}
		seq++
		chunk := AudioFragment(seq, timestamp, pending)
		if !headerSent {
			chunk = append(append([]byte(nil), initBytes...), chunk...)
			headerSent = true
		}
		timestamp += uint64(aacFrameSamples * len(pending))
		pending = pending[:0]
		if err := emit(chunk); err != nil {
			return nil
		}
	}
	return nil
}
