package viamstreamdeck

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.viam.com/rdk/logging"
)

type KeyConfig struct {
	Key int

	// Name optionally labels the key so update_display can address it without
	// depending on its position. It is never validated at load.
	Name string `json:"name,omitempty"`

	Text      string
	TextColor string  `json:"text_color"`
	TextFont  *string `json:"text_font,omitempty"`

	Color string
	Image string

	Component string
	Method    string
	Args      []interface{}
}

func (kc *KeyConfig) Validate() error {
	if kc.Component == "" {
		return fmt.Errorf("need a component")
	}
	if kc.Method == "" {
		return fmt.Errorf("need a method")
	}

	// Validate font exists (if specified)
	if kc.TextFont != nil {
		if _, ok := assetFonts[*kc.TextFont]; !ok {
			availableFonts := []string{}
			for fontName := range assetFonts {
				availableFonts = append(availableFonts, fontName)
			}
			sort.Strings(availableFonts)
			return fmt.Errorf("unknown font %s. Available fonts: %s", *kc.TextFont, strings.Join(availableFonts, ", "))
		}
	}

	// Validate image exists (if specified)
	if kc.Image != "" {
		if _, ok := assetImages[kc.Image]; !ok {
			availableImages := []string{}
			for imageName := range assetImages {
				availableImages = append(availableImages, imageName)
			}
			sort.Strings(availableImages)
			return fmt.Errorf("unknown image %s. Available images: %s", kc.Image, strings.Join(availableImages, ", "))
		}
	}

	return nil
}

func (kc *KeyConfig) snakeMethod() string {
	return snakeToCamel(kc.Method)
}

type DialConfig struct {
	Dial      int
	Component string
	Command   string
}

func (dc *DialConfig) Validate() error {
	if dc.Component == "" {
		return fmt.Errorf("need a component")
	}
	if dc.Command == "" {
		return fmt.Errorf("need a command")
	}
	return nil
}

type AssetsConfig struct {
	Fonts  []string `json:"fonts,omitempty"`
	Images []string `json:"images,omitempty"`
}

type Config struct {
	Brightness  int
	Keys        []KeyConfig            `json:"keys,omitempty"`
	Pages       map[string][]KeyConfig `json:"pages,omitempty"`
	InitialPage string                 `json:"initial_page,omitempty"`
	Dials       []DialConfig
	Assets      *AssetsConfig `json:"assets,omitempty"`
	Serial      string        `json:"serial,omitempty"`
}

type UpdateDisplayCommand struct {
	Page       string                            `mapstructure:"page"`
	Brightness *int                              `mapstructure:"brightness"`
	Keys       map[string]map[string]interface{} `mapstructure:"keys"`
	Dials      map[string]map[string]interface{} `mapstructure:"dials"`
}

func (c *Config) Validate(p string) ([]string, []string, error) {
	// Create logger for validation
	logger := logging.NewLogger("viamstreamdeck-config")

	// Load external assets FIRST before validating
	if c.Assets != nil {
		err := LoadExternalAssets(c.Assets)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load external assets: %w", err)
		}

		// Debug log all loaded fonts
		fontNames := []string{}
		for fontName := range assetFonts {
			fontNames = append(fontNames, fontName)
		}
		sort.Strings(fontNames)
		logger.Debugf("Loaded fonts: %s", strings.Join(fontNames, ", "))

		// Debug log all loaded images
		imageNames := []string{}
		for imageName := range assetImages {
			imageNames = append(imageNames, imageName)
		}
		sort.Strings(imageNames)
		logger.Debugf("Loaded images: %s", strings.Join(imageNames, ", "))
	}

	ret := []string{}

	// Validate that we have either Keys or Pages, but not both
	if len(c.Keys) > 0 && len(c.Pages) > 0 {
		return nil, nil, fmt.Errorf("cannot specify both 'keys' and 'pages' in config")
	}

	// If neither is specified, that's an error
	if len(c.Keys) == 0 && len(c.Pages) == 0 {
		return nil, nil, fmt.Errorf("must specify either 'keys' or 'pages' in config")
	}

	for _, k := range c.Keys {
		err := k.Validate()
		if err != nil {
			return nil, nil, err
		}

		if !slices.Contains(ret, k.Component) {
			ret = append(ret, k.Component)
		}
	}

	for pageName, keys := range c.Pages {
		if pageName == "" {
			return nil, nil, fmt.Errorf("page name cannot be empty")
		}
		for _, k := range keys {
			err := k.Validate()
			if err != nil {
				return nil, nil, fmt.Errorf("page %s: %w", pageName, err)
			}

			if !slices.Contains(ret, k.Component) {
				ret = append(ret, k.Component)
			}
		}
	}

	// Validate initial_page - required when using pages
	if len(c.Pages) > 0 {
		if c.InitialPage == "" {
			return nil, nil, fmt.Errorf("initial_page is required when using pages")
		}
		if _, ok := c.Pages[c.InitialPage]; !ok {
			return nil, nil, fmt.Errorf("initial_page '%s' not found in pages", c.InitialPage)
		}
	}

	// Validate dials
	for _, d := range c.Dials {
		err := d.Validate()
		if err != nil {
			return nil, nil, err
		}

		if !slices.Contains(ret, d.Component) {
			ret = append(ret, d.Component)
		}
	}

	return nil, ret, nil
}

// GetPageNames returns a sorted list of page names
func (c *Config) GetPageNames() []string {
	names := make([]string, 0, len(c.Pages))
	for name := range c.Pages {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// GetKeysForPage returns the keys for the given page
func (c *Config) GetKeysForPage(pageName string) ([]KeyConfig, error) {
	if len(c.Keys) > 0 {
		if pageName != "" {
			return nil, fmt.Errorf("pages not supported in this config")
		}
		return c.Keys, nil
	}

	keys, ok := c.Pages[pageName]
	if !ok {
		return nil, fmt.Errorf("page %s not found", pageName)
	}
	return keys, nil
}

// resolveKeyRef maps an update_display key reference to a key index, falling
// back to the name of exactly one key.
//
// On a flat `keys` config the number is read as it always was, with Sscanf, so
// "4abc" is key 4. With `pages` the rule is strict: only a whole number is an
// index, and "4abc" is looked up as a name.
func resolveKeyRef(ref string, keys []KeyConfig, flat bool) (int, error) {
	if flat {
		var n int
		if _, err := fmt.Sscanf(ref, "%d", &n); err == nil {
			return n, nil
		}
	} else if n, err := strconv.Atoi(ref); err == nil {
		return n, nil
	}

	found, count := 0, 0
	for _, k := range keys {
		if k.Name != "" && k.Name == ref {
			found = k.Key
			count++
		}
	}
	switch count {
	case 0:
		return 0, fmt.Errorf("invalid key reference %q: not a key number, and no key has that name", ref)
	case 1:
		return found, nil
	}
	return 0, fmt.Errorf("key name %q is ambiguous: %d keys have it", ref, count)
}
