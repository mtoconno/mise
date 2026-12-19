// Package combustion decodes the Bluetooth LE data formats published by
// Combustion Inc. (https://github.com/combustion-inc/combustion-documentation).
//
// All multi-bit fields in the specification are little-endian packed
// bitfields: "bit 1" of a field is the least significant bit of its first
// byte. Multi-byte integers are little-endian.
package combustion

import "encoding/binary"

// VendorID is Combustion Inc.'s Bluetooth SIG company identifier.
const VendorID uint16 = 0x09C7

// ProductType identifies the kind of device that produced a packet.
type ProductType uint8

const (
	ProductUnknown ProductType = 0
	ProductProbe   ProductType = 1
	ProductNode    ProductType = 2 // MeatNet repeater (used in repeated probe adverts)
	ProductGauge   ProductType = 3
	ProductDisplay ProductType = 4
	ProductBooster ProductType = 5
	ProductEngine  ProductType = 6
)

func (p ProductType) String() string {
	switch p {
	case ProductProbe:
		return "probe"
	case ProductNode:
		return "repeater"
	case ProductGauge:
		return "gauge"
	case ProductDisplay:
		return "display"
	case ProductBooster:
		return "booster"
	case ProductEngine:
		return "engine"
	default:
		return "unknown"
	}
}

// bits reads n (<= 64) bits starting at bit offset off (0-based, LSB-first).
func bits(data []byte, off, n int) uint64 {
	var v uint64
	for i := 0; i < n; i++ {
		k := off + i
		if (data[k/8]>>(k%8))&1 == 1 {
			v |= 1 << i
		}
	}
	return v
}

func u16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func u32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

// asciiSerial trims NUL padding from a fixed-width alphanumeric serial number.
func asciiSerial(b []byte) string {
	end := len(b)
	for end > 0 && (b[end-1] == 0 || b[end-1] == ' ') {
		end--
	}
	return string(b[:end])
}
