package viamstreamdeck

import (
	"context"
	"errors"
	"image"
	"testing"

	"github.com/dh1tw/streamdeck"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/generic"
	"go.viam.com/test"
)

type fakeDeck struct {
	drawErr error
	closes  int
}

func (d *fakeDeck) SetBrightness(uint16) error { return nil }
func (d *fakeDeck) WriteText(int, streamdeck.TextButton) error {
	return d.drawErr
}

func (d *fakeDeck) WriteTextOnImage(int, image.Image, []streamdeck.TextLine) error {
	return d.drawErr
}
func (d *fakeDeck) FillImage(int, image.Image) error  { return d.drawErr }
func (d *fakeDeck) ClearBtn(int) error                { return nil }
func (d *fakeDeck) ClearAllBtns() error               { return nil }
func (d *fakeDeck) SetBtnEventCb(streamdeck.BtnEvent) {}
func (d *fakeDeck) Close() error                      { d.closes++; return nil }

func oneKeyConfig() *Config {
	return &Config{Keys: []KeyConfig{{Key: 0, Text: "Stop", Component: "missing", Method: "do_command"}}}
}

func TestStartOnDeckClosesTheDeckWhenKeysCannotBeDrawn(t *testing.T) {
	sd := &fakeDeck{drawErr: errors.New("write failed")}

	_, err := startOnDeck(context.Background(), generic.Named("deck"), resource.Dependencies{},
		ModelOriginal2, oneKeyConfig(), logging.NewTestLogger(t), sd)

	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, sd.closes, test.ShouldEqual, 1)
}

func TestStartOnDeckKeepsTheDeckOpenWhenSetupSucceeds(t *testing.T) {
	sd := &fakeDeck{}

	sdc, err := startOnDeck(context.Background(), generic.Named("deck"), resource.Dependencies{},
		ModelOriginal2, oneKeyConfig(), logging.NewTestLogger(t), sd)

	test.That(t, err, test.ShouldBeNil)
	test.That(t, sd.closes, test.ShouldEqual, 0)
	test.That(t, sdc.Close(context.Background()), test.ShouldBeNil)
	test.That(t, sd.closes, test.ShouldEqual, 1)
}
