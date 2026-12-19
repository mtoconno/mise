// Package telemetry defines the device readings that flow from a source
// (Bluetooth, simulator or a remote bridge) into the cook manager. All
// temperatures are Fahrenheit.
package telemetry

import (
	"time"

	"github.com/mtoconno/mise/internal/combustion"
)

// Prediction is the probe's on-device prediction.
type Prediction struct {
	State     string  `json:"state"`
	Seconds   int     `json:"seconds"`
	SetPointF float64 `json:"set_point_f"`
	EstCoreF  float64 `json:"est_core_f"`
}

// Probe is a Predictive Probe reading.
type Probe struct {
	Serial   string     `json:"serial"`
	ProbeID  int        `json:"probe_id"`
	ColorID  int        `json:"color_id"`
	Mode     string     `json:"mode"`
	CoreF    float64    `json:"core_f"`
	SurfaceF float64    `json:"surface_f"`
	AmbientF float64    `json:"ambient_f"`
	TempsF   [8]float64 `json:"temps_f"`
	// Which of T1..T8 the probe is using for core, surface and ambient
	// (1-based). The core is the coldest sensor in the meat.
	CoreSensor    int         `json:"core_sensor,omitempty"`
	SurfaceSensor int         `json:"surface_sensor,omitempty"`
	AmbientSensor int         `json:"ambient_sensor,omitempty"`
	BatteryLow    bool        `json:"battery_low"`
	Prediction    *Prediction `json:"prediction,omitempty"`
}

// Engine is a Combustion Engine (fan controller) reading. HasStatus is false
// when the reading came from an advertisement, which carries no fan data.
type Engine struct {
	Serial          string  `json:"serial"`
	HasStatus       bool    `json:"has_status"`
	SetPointF       float64 `json:"set_point_f"`
	ControlTempF    float64 `json:"control_temp_f"`
	ControlValid    bool    `json:"control_valid"`
	LidOpen         bool    `json:"lid_open"`
	FanState        string  `json:"fan_state"`
	FanPct          float64 `json:"fan_pct"` // measured speed
	DutyPct         float64 `json:"duty_pct"`
	CommandedPct    float64 `json:"commanded_pct"`
	ControllerState string  `json:"controller_state"`
	BatteryV        float64 `json:"battery_v"`
}

// Gauge is a Giant Grill Gauge reading: one sensor in the pit.
type Gauge struct {
	Serial string `json:"serial"`
	// GaugeID is the ID shown to the user (stored 0 = "1"); 0 when the
	// Gauge's firmware doesn't send one.
	GaugeID       int     `json:"gauge_id,omitempty"`
	TempF         float64 `json:"temp_f"` // meaningful only when SensorPresent
	SensorPresent bool    `json:"sensor_present"`
	Overheating   bool    `json:"overheating,omitempty"`
	BatteryLow    bool    `json:"battery_low,omitempty"`
}

// Reading is one update from a device.
type Reading struct {
	Time   time.Time `json:"time"`
	Probe  *Probe    `json:"probe,omitempty"`
	Engine *Engine   `json:"engine,omitempty"`
	Gauge  *Gauge    `json:"gauge,omitempty"`
}

// FromGauge converts a decoded Gauge advertisement or status message.
func FromGauge(g *combustion.Gauge) *Gauge {
	out := &Gauge{
		Serial:        g.Serial,
		TempF:         CtoF(g.TempC),
		SensorPresent: g.SensorPresent,
		Overheating:   g.Overheating,
		BatteryLow:    g.BatteryLow,
	}
	if g.HasID {
		out.GaugeID = int(g.ID) + 1
	}
	return out
}

// CtoF converts Celsius to Fahrenheit.
func CtoF(c float64) float64 { return c*9/5 + 32 }

// FtoC converts Fahrenheit to Celsius.
func FtoC(f float64) float64 { return (f - 32) * 5 / 9 }

var modeNames = map[combustion.ProbeMode]string{
	combustion.ModeNormal:      "normal",
	combustion.ModeInstantRead: "instant_read",
	combustion.ModeError:       "error",
}

var controllerNames = []string{"idle", "startup", "probe", "observe", "rest"}

// FromProbe converts a decoded probe packet.
func FromProbe(p *combustion.ProbeData) *Probe {
	out := &Probe{
		Serial:     p.SerialString(),
		ProbeID:    int(p.ProbeID),
		ColorID:    int(p.ColorID),
		Mode:       modeNames[p.Mode],
		CoreF:      CtoF(p.CoreC),
		SurfaceF:   CtoF(p.SurfaceC),
		AmbientF:   CtoF(p.AmbientC),
		BatteryLow: p.BatteryLow,

		CoreSensor:    p.CoreIdx + 1,
		SurfaceSensor: p.SurfaceIdx + 1,
		AmbientSensor: p.AmbientIdx + 1,
	}
	for i, t := range p.TempsC {
		out.TempsF[i] = CtoF(t)
	}
	if pr := p.Prediction; pr != nil {
		out.Prediction = &Prediction{
			State:     pr.State.String(),
			Seconds:   pr.Seconds,
			SetPointF: CtoF(pr.SetPointC),
			EstCoreF:  CtoF(pr.EstCoreC),
		}
	}
	return out
}

// FromEngineStatus converts a decoded Engine Status message.
func FromEngineStatus(e *combustion.EngineStatus) *Engine {
	cs := "unknown"
	if int(e.ControllerState) < len(controllerNames) {
		cs = controllerNames[e.ControllerState]
	}
	return &Engine{
		Serial:          e.Serial,
		HasStatus:       true,
		SetPointF:       CtoF(e.SetPointC),
		ControlTempF:    CtoF(e.ControlTempC),
		ControlValid:    e.ControlTempValid(),
		LidOpen:         e.Flags.LidOpen || e.FanState == combustion.FanLidOpen,
		FanState:        e.FanState.String(),
		FanPct:          float64(e.MeasuredPct),
		DutyPct:         float64(e.DutyPct),
		CommandedPct:    float64(e.CommandedPct),
		ControllerState: cs,
		BatteryV:        e.BatteryVolts,
	}
}

// FromEngineAdvert converts an Engine advertisement (no fan data).
func FromEngineAdvert(a *combustion.EngineAdvert) *Engine {
	return &Engine{
		Serial:    a.Serial,
		SetPointF: CtoF(a.SetPointC),
		LidOpen:   a.Flags.LidOpen,
	}
}
