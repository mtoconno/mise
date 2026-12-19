package combustion

import (
	"encoding/binary"
	"math"
	"testing"
)

// putBits writes v into n bits at bit offset off, LSB-first.
func putBits(b []byte, off, n int, v uint64) {
	for i := 0; i < n; i++ {
		k := off + i
		if (v>>i)&1 == 1 {
			b[k/8] |= 1 << (k % 8)
		} else {
			b[k/8] &^= 1 << (k % 8)
		}
	}
}

func rawTemps(c [8]float64) []byte {
	b := make([]byte, 13)
	for i, t := range c {
		putBits(b, i*13, 13, uint64(math.Round((t+20)/0.05)))
	}
	return b
}

func near(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 0.051 {
		t.Errorf("%s = %.3f, want %.3f", name, got, want)
	}
}

func TestCRCKnownVector(t *testing.T) {
	// CRC-16/CCITT-FALSE check value.
	if got := crc16CCITT([]byte("123456789")); got != 0x29B1 {
		t.Fatalf("crc = %#04x, want 0x29b1", got)
	}
}

func TestBitsLSBFirst(t *testing.T) {
	b := []byte{0b1010_1100, 0b0000_0001}
	if got := bits(b, 2, 4); got != 0b1011 {
		t.Fatalf("bits = %b", got)
	}
	if got := bits(b, 6, 3); got != 0b110 {
		t.Fatalf("bits across byte = %b", got)
	}
}

func TestParseProbeAdvert(t *testing.T) {
	temps := [8]float64{60.5, 61, 62.25, 65, 90, 120, 135.5, 140}
	d := make([]byte, probeAdvertLen)
	d[0] = byte(ProductProbe)
	binary.LittleEndian.PutUint32(d[1:5], 0x1000ABCD)
	copy(d[5:18], rawTemps(temps))
	d[18] = 0 | 1<<2 | 3<<5 // normal mode, color 1, id 4
	// battery low, core=T2 (1), surface=T6 (idx 2 -> 5), ambient=T8 (idx 3 -> 7)
	d[19] = 1 | 1<<1 | 2<<4 | 3<<6
	p, err := ParseProbeAdvert(d)
	if err != nil {
		t.Fatal(err)
	}
	if p.SerialString() != "1000ABCD" || p.ProbeID != 4 || p.ColorID != 1 || !p.BatteryLow {
		t.Fatalf("unexpected header fields: %+v", p)
	}
	for i := range temps {
		near(t, "T", p.TempsC[i], temps[i])
	}
	near(t, "core", p.CoreC, 61)
	near(t, "surface", p.SurfaceC, 120)
	near(t, "ambient", p.AmbientC, 140)
}

func TestNodeProbeStatusWithPrediction(t *testing.T) {
	payload := make([]byte, 105)
	binary.LittleEndian.PutUint32(payload[0:4], 42)
	copy(payload[12:25], rawTemps([8]float64{70, 71, 72, 80, 100, 110, 115, 120}))
	payload[26] = 0 // core T1, surface T4, ambient T5
	pred := payload[27:34]
	putBits(pred, 0, 4, uint64(PredPredicting))
	putBits(pred, 4, 2, 1)
	putBits(pred, 6, 2, 1)
	putBits(pred, 8, 10, 950) // 95.0 C
	putBits(pred, 18, 10, 40) // 4.0 C
	putBits(pred, 28, 17, 4321)
	putBits(pred, 45, 11, 900) // 70.0 C
	p, err := ParseNodeProbeStatus(payload)
	if err != nil {
		t.Fatal(err)
	}
	pr := p.Prediction
	if pr.State != PredPredicting || pr.Seconds != 4321 || pr.Mode != 1 || pr.Type != 1 {
		t.Fatalf("bad prediction %+v", pr)
	}
	near(t, "setpoint", pr.SetPointC, 95)
	near(t, "heat start", pr.HeatStartC, 4)
	near(t, "est core", pr.EstCoreC, 70)
	near(t, "ambient", p.AmbientC, 100)
}

func engineStatusPayload() []byte {
	p := make([]byte, engineStatusLen)
	copy(p[0:10], "ENG1234567")
	p[26] = 41 // 4.1 V
	putBits(p[27:29], 0, 13, 1272)
	putBits(p[29:31], 0, 13, 1250)
	p[31] = byte(ProductProbe)
	p[44] = 0x01 | 0x02 // app mode, control connected
	p[45] = byte(FanOn)
	p[46] = 37
	p[47] = 40
	p[48] = 38
	p[64] = byte(0xF6) // -10 -> -0.010 C/s
	return p
}

func TestParseEngineStatus(t *testing.T) {
	e, err := ParseEngineStatus(engineStatusPayload())
	if err != nil {
		t.Fatal(err)
	}
	if e.Serial != "ENG1234567" || e.FanState != FanOn || e.MeasuredPct != 38 || e.DutyPct != 37 {
		t.Fatalf("bad engine status %+v", e)
	}
	near(t, "setpoint", e.SetPointC, 107.2)
	near(t, "control", e.ControlTempC, 105)
	near(t, "battery", e.BatteryVolts, 4.1)
	near(t, "drift", e.DriftCPerSec, -0.010)
	if !e.ControlTempValid() {
		t.Fatal("control temp should be valid")
	}
}

func TestNodeStreamReassembly(t *testing.T) {
	m1 := EncodeNodeRequest(MsgEngineStatus, 7, engineStatusPayload())
	m2 := EncodeNodeRequest(MsgHeartbeat, 8, []byte{1, 2, 3})
	stream := append([]byte{0x00, 0x13}, m1...) // leading garbage
	stream = append(stream, m2...)

	var s NodeStream
	var got []NodeMessage
	// Feed in awkward 7-byte chunks.
	for i := 0; i < len(stream); i += 7 {
		end := i + 7
		if end > len(stream) {
			end = len(stream)
		}
		got = append(got, s.Feed(stream[i:end])...)
	}
	if len(got) != 2 || got[0].Type != MsgEngineStatus || got[1].Type != MsgHeartbeat {
		t.Fatalf("got %d messages: %+v", len(got), got)
	}
	if len(got[0].Payload) != engineStatusLen || s.Dropped != 2 {
		t.Fatalf("payload %d dropped %d", len(got[0].Payload), s.Dropped)
	}

	// Corrupt CRC is rejected and the stream recovers.
	bad := EncodeNodeRequest(MsgHeartbeat, 9, []byte{9})
	bad[len(bad)-1] ^= 0xFF
	msgs := s.Feed(append(bad, m2...))
	if len(msgs) != 1 || msgs[0].Type != MsgHeartbeat || msgs[0].Payload[0] != 1 {
		t.Fatalf("recovery failed: %+v", msgs)
	}
}
