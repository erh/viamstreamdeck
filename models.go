package viamstreamdeck

import (
	"context"
	"fmt"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/generic"

	"github.com/bearsh/hid"
	"github.com/dh1tw/streamdeck"
)

var NamespaceFamily = resource.ModelNamespace("erh").WithFamily("viam-streamdeck")

type ModelSetup struct {
	Model resource.Model
	Conf  streamdeck.Config
}

var ModelPlus = &ModelSetup{NamespaceFamily.WithModel("streamdeck-plus"), streamdeck.Plus}
var ModelOriginal = &ModelSetup{NamespaceFamily.WithModel("streamdeck-original"), streamdeck.Original}
var ModelOriginal2 = &ModelSetup{NamespaceFamily.WithModel("streamdeck-original2"), streamdeck.Original2}

var Models = []*ModelSetup{
	ModelPlus,
	ModelOriginal,
	ModelOriginal2,
}

var ModelAny = NamespaceFamily.WithModel("streamdeck-any")

func init() {
	for _, ms := range Models {
		resource.RegisterService(generic.API, ms.Model, resource.Registration[resource.Resource, *Config]{
			Constructor: func(ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger) (resource.Resource, error) {

				newConf, err := resource.NativeConfig[*Config](conf)
				if err != nil {
					return nil, err
				}

				return NewStreamDeck(ctx, conf.ResourceName(), deps, ms, newConf, logger)
			},
		})
	}

	resource.RegisterService(generic.API, ModelAny, resource.Registration[resource.Resource, *Config]{
		Constructor: func(ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger) (resource.Resource, error) {
			newConf, err := resource.NativeConfig[*Config](conf)
			if err != nil {
				return nil, err
			}

			return NewStreamDeck(ctx, conf.ResourceName(), deps, nil, newConf, logger)
		},
	})

}

func FindAttachedStreamDeck() *ModelSetup {
	ms, _ := findAttachedStreamDeck("")
	return ms
}

func findAttachedStreamDeck(serial string) (*ModelSetup, error) {
	return matchStreamDeck(hid.Enumerate(streamdeck.VendorID, 0), serial)
}

func matchStreamDeck(devices []hid.DeviceInfo, serial string) (*ModelSetup, error) {
	// Keep the existing model priority regardless of USB enumeration order.
	for _, ms := range Models {
		for _, device := range devices {
			if device.ProductID == ms.Conf.ProductID && (serial == "" || device.Serial == serial) {
				return ms, nil
			}
		}
	}
	if serial != "" {
		return nil, fmt.Errorf("no supported streamdeck found with serial %q", serial)
	}
	return nil, fmt.Errorf("no streamdeck found")
}
