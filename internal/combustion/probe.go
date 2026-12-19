package combustion

import (
	"errors"
	"fmt"
)

// ProbeMode is the probe's operating mode.
type ProbeMode uint8

const (
	ModeNormal      ProbeMode = 0
	ModeInstantRead ProbeMode = 1
	ModeError       ProbeMode = 3
)

// PredictionState mirrors the probe's prediction state machine.
type PredictionState uint8

const (
	PredNotInserted PredictionState = 0
	PredInserted    PredictionState = 1
	PredWarming     PredictionState = 2
	PredPredicting  PredictionState = 3
	PredDone        PredictionState = 4
	PredUnknown     PredictionState = 15
)

func (s PredictionState) String() string {
	switch s {
	case PredNotInserted:
		return "not_inserted"
	case PredInserted:
		return "inserted"
	case PredWarming:
		return "warming"
	case PredPredicting:
		return "predicting"
	case PredDone:
		return "removal_done"
	default:
		return "unknown"
	}
}

// Prediction is the probe's own (on-device) cook prediction.
type Prediction struct {
	State      PredictionState
	Mode       uint8 // 0 none, 1 time to removal, 2 removal and resting
	Type       uint8 // 0 none, 1 removal, 2 resting
	SetPointC  float64
	HeatStartC float64
	Seconds    int // prediction value, seconds from now
	EstCoreC   float64
}

// ProbeData is the decoded temperature state of a Predictive Probe, from
// either an advertisement (no prediction) or a status notification.
type ProbeData struct {
	Serial     uint32
	Mode       ProbeMode
	ColorID    uint8
	ProbeID    uint8 // 1-8
	BatteryLow bool
	TempsC     [8]float64 // T1 (tip) .. T8 (handle end)
	CoreC      float64    // virtual core sensor
	SurfaceC   float64    // virtual surface sensor
	AmbientC   float64    // virtual ambient sensor
	CoreIdx    int        // 0-based index into TempsC
	SurfaceIdx int
	AmbientIdx int
	Prediction *Prediction // nil when decoded from an advertisement
	Overheat   uint8
	// Hops is the MeatNet hop count from Network Information (0 = direct).
	Hops uint8
}

// SerialString formats the probe serial the way Combustion's apps do.
func (p *ProbeData) SerialString() string { return fmt.Sprintf("%08X", p.Serial) }

// decodeRawTemps decodes the 13-byte packed thermistor field.
func decodeRawTemps(b []byte) [8]float64 {
	var t [8]float64
	for i := 0; i < 8; i++ {
		raw := bits(b, i*13, 13)
		t[i] = float64(raw)*0.05 - 20
	}
	return t
}

func (p *ProbeData) applyModeID(b byte) {
	p.Mode = ProbeMode(b & 0x03)
	p.ColorID = (b >> 2) & 0x07
	p.ProbeID = ((b >> 5) & 0x07) + 1
}

func (p *ProbeData) applyBatteryVirtual(b byte) {
	p.BatteryLow = b&0x01 == 1
	p.CoreIdx = int((b >> 1) & 0x07)    // T1..T6
	p.SurfaceIdx = int((b>>4)&0x03) + 3 // T4..T7
	p.AmbientIdx = int((b>>6)&0x03) + 4 // T5..T8
	if p.CoreIdx > 5 {
		p.CoreIdx = 0
	}
	p.CoreC = p.TempsC[p.CoreIdx]
	p.SurfaceC = p.TempsC[p.SurfaceIdx]
	p.AmbientC = p.TempsC[p.AmbientIdx]
}

func decodePrediction(b []byte) *Prediction {
	return &Prediction{
		State:      PredictionState(bits(b, 0, 4)),
		Mode:       uint8(bits(b, 4, 2)),
		Type:       uint8(bits(b, 6, 2)),
		SetPointC:  float64(bits(b, 8, 10)) * 0.1,
		HeatStartC: float64(bits(b, 18, 10)) * 0.1,
		Seconds:    int(bits(b, 28, 17)),
		EstCoreC:   float64(bits(b, 45, 11))*0.1 - 20,
	}
}

// probeAdvertLen is the manufacturer-data length after the 2-byte vendor ID.
const probeAdvertLen = 1 + 4 + 13 + 1 + 1 + 1 + 1

// ParseProbeAdvert decodes a probe advertisement, or a probe advertisement
// repeated by a MeatNet node. data is the manufacturer data *without* the
// 2-byte vendor ID (which is how most BLE stacks hand it over).
func ParseProbeAdvert(data []byte) (*ProbeData, error) {
	if len(data) < probeAdvertLen {
		return nil, fmt.Errorf("probe advert too short: %d bytes", len(data))
	}
	pt := ProductType(data[0])
	if pt != ProductProbe && pt != ProductNode {
		return nil, fmt.Errorf("not a probe advert: product type %d", pt)
	}
	p := &ProbeData{Serial: u32(data[1:5])}
	if p.Serial == 0 {
		// Seen in the field from a MeatNet node: an empty slot with all-zero
		// data, which decodes to -20C. Never a real probe.
		return nil, errors.New("probe advert with serial 0")
	}
	p.TempsC = decodeRawTemps(data[5:18])
	p.applyModeID(data[18])
	p.applyBatteryVirtual(data[19])
	p.Hops = data[20] & 0x03
	p.Overheat = data[21]
	return p, nil
}

// probeStatusMinLen is the MeatNet Probe Status (0x45) payload length without
// the trailing session fields added in later firmware.
const probeStatusMinLen = 99

// ParseNodeProbeStatus decodes the payload of a MeatNet Probe Status (0x45)
// UART message.
func ParseNodeProbeStatus(payload []byte) (*ProbeData, error) {
	if len(payload) < probeStatusMinLen {
		return nil, fmt.Errorf("probe status too short: %d bytes", len(payload))
	}
	p := &ProbeData{Serial: u32(payload[0:4])}
	if p.Serial == 0 {
		return nil, errors.New("probe status with serial 0")
	}
	// payload[4:12] is the log range.
	p.TempsC = decodeRawTemps(payload[12:25])
	p.applyModeID(payload[25])
	p.applyBatteryVirtual(payload[26])
	p.Prediction = decodePrediction(payload[27:34])
	// 34..44 food safe data, 44..52 food safe status.
	p.Hops = payload[52] & 0x03
	p.Overheat = payload[53]
	return p, nil
}
