package viamstreamdeck

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dh1tw/streamdeck"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/generic"
	"go.viam.com/rdk/testutils/inject"
	"go.viam.com/test"
)

// stopKeys is a switch key followed by a STOP key.
func stopKeys() []KeyConfig {
	return []KeyConfig{
		{Key: 0, Component: "sw", Method: "set_position", Args: []interface{}{0.0}},
		{Key: 1, Text: "STOP", Component: "stop", Method: "do_command"},
	}
}

// stopDeps returns a switch that reads its position with getPosition, and a stop
// service that signals the returned channel when it is called.
func stopDeps(getPosition func(context.Context) (uint32, error)) (resource.Dependencies, chan struct{}) {
	sw := inject.NewSwitch("sw")
	sw.GetNumberOfPositionsFunc = func(context.Context, map[string]interface{}) (uint32, []string, error) {
		return 1, []string{"first"}, nil
	}
	sw.GetPositionFunc = func(ctx context.Context, _ map[string]interface{}) (uint32, error) {
		return getPosition(ctx)
	}

	stopped := make(chan struct{}, 1)
	stop := inject.NewGenericService("stop")
	stop.DoFunc = func(context.Context, map[string]interface{}) (map[string]interface{}, error) {
		stopped <- struct{}{}
		return nil, nil
	}
	return resource.Dependencies{sw.Name(): sw, stop.Name(): stop}, stopped
}

func startTestDeck(t *testing.T, conf *Config, deps resource.Dependencies, sd deck) *streamdeckComponent {
	t.Helper()
	sdc, err := startOnDeck(context.Background(), generic.Named("deck"), deps, ModelOriginal2, conf, logging.NewTestLogger(t), sd)
	test.That(t, err, test.ShouldBeNil)
	t.Cleanup(func() { test.That(t, sdc.Close(context.Background()), test.ShouldBeNil) })
	return sdc
}

func pressStop(t *testing.T, sdc *streamdeckComponent, stopped chan struct{}) {
	t.Helper()
	go func() {
		_ = sdc.HandleEvent(context.Background(), streamdeck.State{}, streamdeck.Event{Kind: streamdeck.EventKeyReleased, Which: 1})
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("STOP was not delivered")
	}
}

func TestStopWorksWhileASwitchHangs(t *testing.T) {
	var hang atomic.Bool
	hanging := make(chan struct{}, 100)
	deps, stopped := stopDeps(func(ctx context.Context) (uint32, error) {
		if hang.Load() {
			hanging <- struct{}{}
			<-ctx.Done()
			return 0, ctx.Err()
		}
		return 0, nil
	})
	sdc := startTestDeck(t, &Config{Keys: stopKeys()}, deps, newFakeDeck())

	hang.Store(true)
	<-hanging // a redraw is now stuck on the switch
	pressStop(t, sdc, stopped)
}

func TestStopWorksDuringAPageSwitchToAHungSwitch(t *testing.T) {
	hanging := make(chan struct{}, 100)
	deps, stopped := stopDeps(func(ctx context.Context) (uint32, error) {
		hanging <- struct{}{}
		<-ctx.Done()
		return 0, ctx.Err()
	})
	fd := newFakeDeck()
	conf := &Config{InitialPage: "a", Pages: map[string][]KeyConfig{"a": {stopKeys()[1]}, "b": stopKeys()}}
	sdc := startTestDeck(t, conf, deps, fd)

	done := make(chan error, 1)
	go func() { done <- sdc.setPage(context.Background(), "b") }()
	<-hanging // the page switch is stuck on the switch key, which is listed before STOP
	pressStop(t, sdc, stopped)

	// The switch is given up on rather than waited for forever.
	select {
	case err := <-done:
		test.That(t, err, test.ShouldBeNil)
	case <-time.After(2 * componentTimeout):
		t.Fatal("the page switch never finished")
	}
	test.That(t, fd.button(0), test.ShouldEqual, "image+text:sw")
}

func TestAFailingSwitchDoesNotTakeDownTheDeck(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	deps, stopped := stopDeps(func(context.Context) (uint32, error) {
		if fail.Load() {
			return 0, errors.New("switch offline")
		}
		return 0, nil
	})
	fd := newFakeDeck()
	sdc := startTestDeck(t, &Config{Keys: stopKeys()}, deps, fd)

	test.That(t, fd.button(0), test.ShouldEqual, "image+text:sw")
	test.That(t, fd.button(1), test.ShouldEqual, "text:STOP")
	pressStop(t, sdc, stopped)

	// The key recovers with the switch.
	fail.Store(false)
	test.That(t, sdc.reconfigure(context.Background(), deps, sdc.conf), test.ShouldBeNil)
	test.That(t, fd.button(0), test.ShouldEqual, "text:first")
}

func TestAPageWithABadKeyStillRegistersTheOthers(t *testing.T) {
	deps, stopped := stopDeps(func(context.Context) (uint32, error) { return 0, nil })
	bad := stopKeys()
	bad[0].Args = []interface{}{7.0} // the switch has one position
	conf := &Config{InitialPage: "a", Pages: map[string][]KeyConfig{"a": {bad[1]}, "b": bad}}
	sdc := startTestDeck(t, conf, deps, newFakeDeck())

	mustErr(t, sdc.setPage(context.Background(), "b"), "invalid position")
	pressStop(t, sdc, stopped)
}

// slowDeck takes a while to draw and notes whether it was closed meanwhile.
type slowDeck struct {
	*fakeDeck
	slow               atomic.Bool
	drawing            atomic.Bool
	started            chan struct{}
	closedWhileDrawing atomic.Bool
}

func (d *slowDeck) WriteText(idx int, tb streamdeck.TextButton) error {
	if d.slow.Load() {
		d.drawing.Store(true)
		defer d.drawing.Store(false)
		select {
		case d.started <- struct{}{}:
		default:
		}
		time.Sleep(100 * time.Millisecond)
	}
	return d.fakeDeck.WriteText(idx, tb)
}

func (d *slowDeck) Close() error {
	if d.drawing.Load() {
		d.closedWhileDrawing.Store(true)
	}
	return d.fakeDeck.Close()
}

func TestCloseWaitsForDrawing(t *testing.T) {
	deps, _ := stopDeps(func(context.Context) (uint32, error) { return 0, nil })
	d := &slowDeck{fakeDeck: newFakeDeck(), started: make(chan struct{}, 1)}
	conf := &Config{InitialPage: "a", Pages: map[string][]KeyConfig{"a": stopKeys()}}
	sdc := startTestDeck(t, conf, deps, d)

	d.slow.Store(true)
	<-d.started
	test.That(t, sdc.Close(context.Background()), test.ShouldBeNil)
	test.That(t, d.closedWhileDrawing.Load(), test.ShouldBeFalse)

	// Nothing can draw afterwards, and closing again does nothing.
	test.That(t, sdc.setPage(context.Background(), "a"), test.ShouldBeError, errClosed)
	_, err := update(sdc, keyUpdate("1", map[string]interface{}{"text": "late"}))
	test.That(t, err, test.ShouldBeError, errClosed)
	test.That(t, sdc.Close(context.Background()), test.ShouldBeNil)
	test.That(t, d.closes, test.ShouldEqual, 1)
}

// Run with -race: validating a config used to write the asset maps while a
// running deck read them.
func TestValidatingAssetsWhileDrawing(t *testing.T) {
	data, err := os.ReadFile("assets/images/x.jpg")
	test.That(t, err, test.ShouldBeNil)
	path := filepath.Join(t.TempDir(), "mine.jpg")
	test.That(t, os.WriteFile(path, data, 0o600), test.ShouldBeNil)

	conf := flatConfig()
	conf.Assets = &AssetsConfig{Images: []string{path}}
	conf.Keys[0].Image = "mine.jpg"
	sdc, _ := newTestComponent(t, conf, "thing")

	done := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 5 && err == nil; i++ {
			_, _, err = conf.Validate("")
		}
		done <- err
	}()
	for {
		select {
		case err := <-done:
			test.That(t, err, test.ShouldBeNil)
			return
		default:
			test.That(t, sdc.updateKeys(context.Background()), test.ShouldBeNil)
		}
	}
}
