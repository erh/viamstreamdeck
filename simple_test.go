package viamstreamdeck

import (
	"context"
	"errors"
	"testing"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/generic"
	"go.viam.com/test"
)

func oneKeyConfig() *Config {
	return &Config{Keys: []KeyConfig{{Key: 0, Text: "Stop", Component: "missing", Method: "do_command"}}}
}

func TestStartOnDeckClosesTheDeckWhenKeysCannotBeDrawn(t *testing.T) {
	sd := newFakeDeck()
	sd.drawErr = errors.New("write failed")

	_, err := startOnDeck(context.Background(), generic.Named("deck"), resource.Dependencies{},
		ModelOriginal2, oneKeyConfig(), logging.NewTestLogger(t), sd)

	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, sd.closes, test.ShouldEqual, 1)
}

func TestStartOnDeckKeepsTheDeckOpenWhenSetupSucceeds(t *testing.T) {
	sd := newFakeDeck()

	sdc, err := startOnDeck(context.Background(), generic.Named("deck"), resource.Dependencies{},
		ModelOriginal2, oneKeyConfig(), logging.NewTestLogger(t), sd)

	test.That(t, err, test.ShouldBeNil)
	test.That(t, sd.closes, test.ShouldEqual, 0)
	test.That(t, sdc.Close(context.Background()), test.ShouldBeNil)
	test.That(t, sd.closes, test.ShouldEqual, 1)
}
