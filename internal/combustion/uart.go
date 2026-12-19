package combustion

import (
	"encoding/binary"
)

// MeatNet node UART message types relevant to monitoring.
const (
	MsgProbeStatus  uint8 = 0x45
	MsgHeartbeat    uint8 = 0x49
	MsgEngineStatus uint8 = 0x70
)

// crc16CCITT computes CRC-16-CCITT (poly 0x1021, init 0xFFFF).
func crc16CCITT(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// NodeMessage is a framed message received from a MeatNet node's UART TX.
type NodeMessage struct {
	Type       uint8 // with the response bit cleared
	IsResponse bool
	Success    bool
	Payload    []byte
}

const (
	nodeReqHeader  = 10
	nodeRespHeader = 15
)

// NodeStream reassembles MeatNet node UART messages from BLE notifications,
// which may split one message across notifications or pack several into one.
type NodeStream struct {
	buf []byte
	// Dropped counts bytes skipped while resynchronising or on CRC errors.
	Dropped int
}

// Feed appends notification bytes and returns every complete, CRC-valid
// message now available.
func (s *NodeStream) Feed(chunk []byte) []NodeMessage {
	s.buf = append(s.buf, chunk...)
	var out []NodeMessage
	for {
		// Find sync bytes.
		i := 0
		for i+1 < len(s.buf) && !(s.buf[i] == 0xCA && s.buf[i+1] == 0xFE) {
			i++
		}
		if i > 0 {
			s.Dropped += i
			s.buf = s.buf[i:]
		}
		if len(s.buf) < 5 {
			break
		}
		typ := s.buf[4]
		isResp := typ&0x80 != 0
		hdr := nodeReqHeader
		if isResp {
			hdr = nodeRespHeader
		}
		if len(s.buf) < hdr {
			break
		}
		plen := int(s.buf[hdr-1])
		total := hdr + plen
		if len(s.buf) < total {
			// Guard against a corrupt length holding the stream hostage.
			if len(s.buf) > 512 {
				s.Dropped += 2
				s.buf = s.buf[2:]
				continue
			}
			break
		}
		want := binary.LittleEndian.Uint16(s.buf[2:4])
		if crc16CCITT(s.buf[4:total]) != want {
			s.Dropped += 2
			s.buf = s.buf[2:]
			continue
		}
		msg := NodeMessage{
			Type:       typ & 0x7F,
			IsResponse: isResp,
			Payload:    append([]byte(nil), s.buf[hdr:total]...),
		}
		if isResp {
			msg.Success = s.buf[13] == 1
		}
		out = append(out, msg)
		s.buf = s.buf[total:]
	}
	return out
}

// EncodeNodeRequest frames a node request; used by tests and simulators.
func EncodeNodeRequest(typ uint8, requestID uint32, payload []byte) []byte {
	b := make([]byte, nodeReqHeader+len(payload))
	b[0], b[1] = 0xCA, 0xFE
	b[4] = typ & 0x7F
	binary.LittleEndian.PutUint32(b[5:9], requestID)
	b[9] = byte(len(payload))
	copy(b[10:], payload)
	binary.LittleEndian.PutUint16(b[2:4], crc16CCITT(b[4:]))
	return b
}
