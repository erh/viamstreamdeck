package viamstreamdeck

import (
	"testing"

	"github.com/bearsh/hid"
	"go.viam.com/rdk/resource"
	"go.viam.com/test"
)

func TestMatchStreamDeck(t *testing.T) {
	devices := []hid.DeviceInfo{
		{ProductID: ModelOriginal2.Conf.ProductID, Serial: "left"},
		{ProductID: ModelOriginal2.Conf.ProductID, Serial: "right"},
		{ProductID: ModelPlus.Conf.ProductID, Serial: "plus"},
	}
	for serial, want := range map[string]*ModelSetup{
		"":      ModelPlus, // Preserve model priority when no serial is configured.
		"left":  ModelOriginal2,
		"right": ModelOriginal2,
	} {
		got, err := matchStreamDeck(devices, serial)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, got, test.ShouldEqual, want)
	}

	got, err := matchStreamDeck(devices, "missing")
	test.That(t, got, test.ShouldBeNil)
	test.That(t, err, test.ShouldNotBeNil)
}

func TestSerialChangeRequiresRebuild(t *testing.T) {
	sdc := &streamdeckComponent{conf: &Config{Serial: "left"}}
	conf := resource.Config{ConvertedAttributes: &Config{Serial: "right"}}
	err := sdc.Reconfigure(t.Context(), nil, conf)
	test.That(t, resource.IsMustRebuildError(err), test.ShouldBeTrue)
	test.That(t, sdc.conf.Serial, test.ShouldEqual, "left")
}
