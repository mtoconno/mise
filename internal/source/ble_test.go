package source

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/combustion"
	"github.com/mtoconno/mise/internal/telemetry"
	"tinygo.org/x/bluetooth"
)

// fakeRadio is an adapter that can be off at the start and never hears a
// device, like one whose scan died when Bluetooth was switched off and on.
type fakeRadio struct {
	mu         sync.Mutex
	offFor     int // Enable fails this many times
	enables    int
	scans      int
	connects   int
	overlapped bool
	stop       chan struct{} // the running scan, nil when none
}

func (f *fakeRadio) Enable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.enables++; f.enables <= f.offFor {
		return errors.New("bluetooth is powered off")
	}
	return nil
}

func (f *fakeRadio) Scan(func(*bluetooth.Adapter, bluetooth.ScanResult)) error {
	f.mu.Lock()
	if f.stop != nil {
		f.overlapped = true
		f.mu.Unlock()
		return errors.New("already scanning")
	}
	f.scans++
	stop := make(chan struct{})
	f.stop = stop
	f.mu.Unlock()
	<-stop
	return nil
}

func (f *fakeRadio) StopScan() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stop == nil {
		return errors.New("not scanning")
	}
	close(f.stop)
	f.stop = nil
	return nil
}

// Connect never answers.
func (f *fakeRadio) Connect(bluetooth.Address, bluetooth.ConnectionParams) (bluetooth.Device, error) {
	f.mu.Lock()
	f.connects++
	f.mu.Unlock()
	select {}
}

func (f *fakeRadio) get(v *int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *v
}

// runBLE starts b and returns a function that stops it and checks it ends
// promptly with no scan left running.
func runBLE(t *testing.T, b *BLE, f *fakeRadio) func() {
	t.Helper()
	b.radio, b.Log = f, slog.New(slog.NewTextHandler(io.Discard, nil))
	b.timing = bleTiming{enableRetry: 5 * time.Millisecond, silence: 40 * time.Millisecond, connectWait: 5 * time.Millisecond, connectMax: 60 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx, make(chan telemetry.Reading, 16)) }()
	return func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("did not stop")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.overlapped {
			t.Error("two scans at once")
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func TestBLEWaitsForBluetoothAndRevivesTheScan(t *testing.T) {
	f := &fakeRadio{offFor: 3}
	stop := runBLE(t, &BLE{}, f)
	eventually(t, "a scan once Bluetooth is on", func() bool { return f.get(&f.scans) == 1 })
	if n := f.get(&f.enables); n != 4 {
		t.Errorf("enabled after %d tries, want 4", n)
	}
	eventually(t, "the silent scan being restarted", func() bool { return f.get(&f.scans) >= 3 })
	stop()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stop != nil {
		t.Error("still scanning after shutdown")
	}
}

func TestBLEStopsWhileBluetoothIsOff(t *testing.T) {
	f := &fakeRadio{offFor: 1 << 30}
	stop := runBLE(t, &BLE{}, f)
	eventually(t, "a retry", func() bool { return f.get(&f.enables) >= 3 })
	stop()
	if n := f.get(&f.scans); n != 0 {
		t.Errorf("%d scans with Bluetooth off", n)
	}
}

func TestBLEScansAgainAfterAStuckConnection(t *testing.T) {
	f := &fakeRadio{}
	b := &BLE{Connect: true}
	stop := runBLE(t, b, f)
	eventually(t, "the first scan", func() bool { return f.get(&f.scans) >= 1 })
	b.noteCandidate(bluetooth.Address{}, combustion.ProductEngine, time.Now())
	eventually(t, "a connection attempt", func() bool { return f.get(&f.connects) >= 1 })
	n := f.get(&f.scans)
	eventually(t, "scanning after the attempt", func() bool { return f.get(&f.scans) > n })
	stop()
}
