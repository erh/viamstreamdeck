package viamstreamdeck

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sort"
	"sync"
	"time"

	"go.uber.org/multierr"

	"github.com/mitchellh/mapstructure"

	toggleswitch "go.viam.com/rdk/components/switch"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"

	"github.com/dh1tw/streamdeck"

	"github.com/erh/vmodutils"

	_ "go.viam.com/rdk/components/arm"
	_ "go.viam.com/rdk/components/base"
	_ "go.viam.com/rdk/components/board"
	_ "go.viam.com/rdk/components/button"
	_ "go.viam.com/rdk/components/camera"
	_ "go.viam.com/rdk/components/generic"
	_ "go.viam.com/rdk/components/gripper"
	_ "go.viam.com/rdk/components/motor"
	_ "go.viam.com/rdk/components/movementsensor"
	_ "go.viam.com/rdk/components/sensor"
	_ "go.viam.com/rdk/services/generic"
	_ "go.viam.com/rdk/services/motion"
	_ "go.viam.com/rdk/services/vision"
)

func NewStreamDeck(ctx context.Context, name resource.Name, deps resource.Dependencies, ms *ModelSetup, conf *Config, logger logging.Logger) (resource.Resource, error) {

	_, _, err := conf.Validate("")
	if err != nil {
		return nil, err
	}

	if ms == nil {
		ms, err = findAttachedStreamDeck(conf.Serial)
		if err != nil {
			return nil, err
		}
	}

	routeStandardLog(logger)
	sd, err := streamdeck.NewStreamDeckWithConfig(&ms.Conf, conf.Serial)
	if err != nil && ms == ModelOriginal {
		// original vs original2 is confusing, try it
		ms = ModelOriginal2
		sd, err = streamdeck.NewStreamDeckWithConfig(&ms.Conf, conf.Serial)
	}
	if err != nil {
		return nil, err
	}

	return startOnDeck(ctx, name, deps, ms, conf, logger, sd)
}

// deck is the part of *streamdeck.StreamDeck the component drives.
type deck interface {
	SetBrightness(b uint16) error
	WriteText(btnIndex int, textBtn streamdeck.TextButton) error
	WriteTextOnImage(btnIndex int, imgIn image.Image, lines []streamdeck.TextLine) error
	FillImage(btnIndex int, img image.Image) error
	ClearBtn(btnIndex int) error
	ClearAllBtns() error
	SetBtnEventCb(ev streamdeck.BtnEvent)
	Close() error
}

// startOnDeck takes ownership of sd: it closes sd if setup fails.
func startOnDeck(ctx context.Context, name resource.Name, deps resource.Dependencies, ms *ModelSetup, conf *Config, logger logging.Logger, sd deck) (*streamdeckComponent, error) {
	sdc := &streamdeckComponent{
		name:   name,
		logger: logger,
		ms:     ms,
		conf:   conf,
		deps:   deps,
		keys:   map[int]KeyConfig{},
		sd:     sd,
	}

	err := sdc.updateBrightness(conf.Brightness)
	if err != nil {
		return nil, multierr.Combine(err, sd.Close())
	}

	if len(conf.Pages) > 0 {
		sdc.currentPage = conf.InitialPage
		logger.Debugf("Initializing with page: %s", sdc.currentPage)
	}

	err = sdc.updateKeys(ctx)
	if err != nil {
		return nil, multierr.Combine(err, sd.Close())
	}

	sdc.sd.SetBtnEventCb(func(s streamdeck.State, e streamdeck.Event) {
		logger.Infof("got event %v", e)
		err := sdc.HandleEvent(context.Background(), s, e)
		if err != nil {
			logger.Errorf("event handler failed for event %v: %v", e, err)
		}
	})

	sdc.startStateChecker()

	return sdc, nil
}

func (sdc *streamdeckComponent) Reconfigure(ctx context.Context, deps resource.Dependencies, conf resource.Config) error {
	newConf, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		return err
	}

	return sdc.reconfigure(ctx, deps, newConf)
}

func (sdc *streamdeckComponent) reconfigure(ctx context.Context, deps resource.Dependencies, newConf *Config) error {
	sdc.configLock.Lock()
	defer sdc.configLock.Unlock()

	if newConf.Serial != sdc.conf.Serial {
		return resource.NewMustRebuildError(sdc.name)
	}

	sdc.stateLock.Lock()
	sdc.deps = deps
	sdc.conf = newConf
	sdc.stateLock.Unlock()

	return sdc.redrawInLock(ctx)
}

// redrawInLock draws the current config. Caller holds configLock.
func (sdc *streamdeckComponent) redrawInLock(ctx context.Context) error {
	if sdc.closed {
		return errClosed
	}

	err := sdc.updateBrightness(sdc.conf.Brightness)
	if err != nil {
		return err
	}

	return sdc.updateKeys(ctx)
}

// componentTimeout limits how long drawing one key waits for the component it
// points at.
const componentTimeout = 2 * time.Second

var errClosed = errors.New("streamdeck is closed")

type streamdeckComponent struct {
	name   resource.Name
	logger logging.Logger
	ms     *ModelSetup

	sd deck

	// configLock serializes everything that draws on the deck or changes what it
	// shows. It is held while waiting on components, so key presses and dial
	// turns must not take it: a component that hangs would block every key.
	configLock  sync.Mutex
	currentPage string
	closed      bool

	// stateLock guards what key presses and dial turns read: deps, keys, conf and
	// its dials. Hold it only briefly, never while drawing or calling a component.
	// Writers hold configLock too, so a holder of configLock can read without it.
	stateLock sync.Mutex
	deps      resource.Dependencies
	conf      *Config
	keys      map[int]KeyConfig

	stopStateChecker context.CancelFunc
	stateCheckerDone sync.WaitGroup
}

// setKey records a key as live, so that pressing it works. Caller holds configLock.
func (sdc *streamdeckComponent) setKey(k KeyConfig) {
	sdc.stateLock.Lock()
	defer sdc.stateLock.Unlock()
	sdc.keys[k.Key] = k
}

func (sdc *streamdeckComponent) updateBrightness(level int) error {
	if level <= 0 {
		return nil
	}
	if level > 100 {
		level = 100
	}
	return sdc.sd.SetBrightness(uint16(level))
}

// applyKeyUpdate merges updates into an existing key config and returns the result
func (sdc *streamdeckComponent) applyKeyUpdate(existing KeyConfig, updates map[string]interface{}) (KeyConfig, error) {
	result := existing

	if text, ok := updates["text"].(string); ok {
		result.Text = text
	}
	if textColor, ok := updates["text_color"].(string); ok {
		result.TextColor = textColor
	}
	if color, ok := updates["color"].(string); ok {
		result.Color = color
	}
	if image, ok := updates["image"].(string); ok {
		result.Image = image
	}
	if component, ok := updates["component"].(string); ok {
		result.Component = component
	}
	if method, ok := updates["method"].(string); ok {
		result.Method = method
	}
	if args, ok := updates["args"].([]interface{}); ok {
		result.Args = args
	}

	return result, nil
}

// applyDialUpdate merges updates into an existing dial config and returns the result
func (sdc *streamdeckComponent) applyDialUpdate(existing DialConfig, updates map[string]interface{}) (DialConfig, error) {
	result := existing

	if component, ok := updates["component"].(string); ok {
		result.Component = component
	}
	if command, ok := updates["command"].(string); ok {
		result.Command = command
	}

	return result, nil
}

func (sdc *streamdeckComponent) isSelfReference(componentName string) bool {
	return componentName == sdc.name.ShortName()
}

// renderKey works out what a key should show, resolving anything it needs from
// the component it points at, but does not touch the deck. It returns a func
// that draws the result, or an error if the key can't be drawn. updateKey draws
// immediately; update_display uses it to vet a key on a page that isn't showing.
func (sdc *streamdeckComponent) renderKey(ctx context.Context, k KeyConfig) (func() error, error) {
	_, ok := vmodutils.FindDep(sdc.deps, k.Component)
	if !ok && !sdc.isSelfReference(k.Component) {
		sdc.logger.Warnf("missing component %v deps: %v", k.Component, sdc.deps)

		return sdc.renderUnavailable(k)
	}

	if snakeToCamel(k.Method) != "DoCommand" && snakeToCamel(k.Method) != "SetPosition" {
		return nil, fmt.Errorf("only support DoCommand and SetPosition now, not %s", k.Method)
	}

	if k.Image != "" {
		img, ok := getImage(k.Image)
		if ok {
			if k.Text != "" {
				return func() error {
					return sdc.sd.WriteTextOnImage(
						k.Key,
						img,
						sdc.ms.SimpleText(k.Text, k.TextColor, k.TextFont),
					)
				}, nil
			}
			return func() error { return sdc.sd.FillImage(k.Key, img) }, nil
		}
		return nil, fmt.Errorf("unknown image [%s]", k.Image)
	}

	if k.readsSwitch() {
		s, err := sdc.findSwitch(k.Component)
		if err != nil {
			return nil, err
		}

		ctx, cancel := context.WithTimeout(ctx, componentTimeout)
		defer cancel()

		_, names, err := s.GetNumberOfPositions(ctx, nil)
		if err != nil {
			sdc.logger.Warnf("can't read switch %v: %v", k.Component, err)
			return sdc.renderUnavailable(k)
		}

		n, err := sdc.findSwitchArg(k)
		if err != nil {
			return nil, err
		}

		if n < 0 || int(n) >= len(names) {
			return nil, fmt.Errorf("invalid position %d", n)
		}

		if k.Color == "" && k.TextColor == "" {
			pos, err := s.GetPosition(ctx, nil)
			if err != nil {
				sdc.logger.Warnf("can't read switch %v: %v", k.Component, err)
				return sdc.renderUnavailable(k)
			}

			if pos == n {
				k.TextColor = "black"
				k.Color = "white"
			} else {
				k.TextColor = "white"
				k.Color = "black"
			}
		}

		k.Text = names[n]
	}

	if k.Text != "" {
		return func() error {
			return sdc.sd.WriteText(k.Key, sdc.ms.SimpleTextButton(k.Text, k.Color, k.TextColor, k.TextFont))
		}, nil
	}

	return nil, fmt.Errorf("nothing to display for key %v", k)
}

// renderUnavailable shows a key whose component is missing or not responding as
// a crossed circle.
func (sdc *streamdeckComponent) renderUnavailable(k KeyConfig) (func() error, error) {
	img, ok := getImage("x.jpg")
	if !ok {
		return nil, fmt.Errorf("can't find dependency %s nore, the x image :(", k.Component)
	}

	return func() error {
		return sdc.sd.WriteTextOnImage(
			k.Key,
			img,
			[]streamdeck.TextLine{{Text: k.Component, PosX: 10, PosY: 30, FontSize: 20, FontColor: getColor("black", "black")}},
		)
	}, nil
}

func (sdc *streamdeckComponent) updateKey(ctx context.Context, k KeyConfig) error {
	draw, err := sdc.renderKey(ctx, k)
	if err != nil {
		return err
	}
	return draw()
}

// applyKeys renders the given keys on the Stream Deck, clearing any
// previously displayed keys that aren't in the new set.
func (sdc *streamdeckComponent) applyKeys(ctx context.Context, keys []KeyConfig) error {
	newKeyIndices := make(map[int]bool)
	for _, k := range keys {
		newKeyIndices[k.Key] = true
	}

	// Clear any keys that are currently configured but not in the new set
	for keyIdx := range sdc.keys {
		if !newKeyIndices[keyIdx] {
			// Clear this key from the display
			err := sdc.sd.ClearBtn(keyIdx)
			if err != nil {
				sdc.logger.Errorf("failed to clear key %d: %v", keyIdx, err)
			}
			// Remove from internal cache
			sdc.stateLock.Lock()
			delete(sdc.keys, keyIdx)
			sdc.stateLock.Unlock()
		}
	}

	// Keys that have to ask a switch what to show go last, so a slow switch
	// doesn't hold up the others.
	var ordered, readers []KeyConfig
	for _, k := range keys {
		if k.readsSwitch() {
			readers = append(readers, k)
		} else {
			ordered = append(ordered, k)
		}
	}
	ordered = append(ordered, readers...)

	// A key that can't be rendered is reported, but doesn't stop the others.
	var errs error
	for _, k := range ordered {
		draw, err := sdc.renderKey(ctx, k)
		if err != nil {
			errs = multierr.Append(errs, fmt.Errorf("key %d: %w", k.Key, err))
			continue
		}
		if err := draw(); err != nil {
			return multierr.Append(errs, err)
		}
		sdc.setKey(k)
	}
	return errs
}

// updateKeys resolves which keys should be displayed based on the current
// config (keys vs pages) and applies them.
func (sdc *streamdeckComponent) updateKeys(ctx context.Context) error {
	var keysToLoad []KeyConfig
	if len(sdc.conf.Keys) > 0 {
		keysToLoad = sdc.conf.Keys
		sdc.currentPage = ""
	} else if len(sdc.conf.Pages) > 0 {
		if sdc.currentPage != "" {
			var err error
			keysToLoad, err = sdc.conf.GetKeysForPage(sdc.currentPage)
			if err != nil {
				// Current page no longer exists, switch to initial_page
				sdc.currentPage = sdc.conf.InitialPage
				keysToLoad, _ = sdc.conf.GetKeysForPage(sdc.currentPage)
			}
		} else {
			// No current page set, use initial_page
			sdc.currentPage = sdc.conf.InitialPage
			keysToLoad, _ = sdc.conf.GetKeysForPage(sdc.currentPage)
		}
	}

	return sdc.applyKeys(ctx, keysToLoad)
}

func (sdc *streamdeckComponent) findSwitchArg(k KeyConfig) (uint32, error) {
	if len(k.Args) == 1 {
		switch v := k.Args[0].(type) {
		case int:
			return uint32(v), nil
		case float64:
			return uint32(v), nil
		case int32:
			return uint32(v), nil
		}
	}
	return 0, fmt.Errorf("need 1 number arg, got: %v", k.Args)
}

func (sdc *streamdeckComponent) findSwitch(name string) (toggleswitch.Switch, error) {
	sdc.stateLock.Lock()
	r, ok := vmodutils.FindDep(sdc.deps, name)
	sdc.stateLock.Unlock()
	if !ok {
		return nil, fmt.Errorf("no resource %s", name)
	}

	s, ok := r.(toggleswitch.Switch)
	if !ok {
		return nil, fmt.Errorf("%s is a %T not switch", name, r)
	}

	return s, nil

}

func (sdc *streamdeckComponent) getKeyConfig(which int) (*KeyConfig, error) {
	sdc.stateLock.Lock()
	defer sdc.stateLock.Unlock()

	k, ok := sdc.keys[which]
	if !ok {
		return nil, fmt.Errorf("no key for %v", which)
	}
	return &k, nil
}

func (sdc *streamdeckComponent) getResourceAndCommandForKey(which int, e streamdeck.Event) (resource.Resource, map[string]interface{}, error) {
	sdc.stateLock.Lock()
	defer sdc.stateLock.Unlock()

	k, ok := sdc.keys[which]
	if !ok {
		return nil, nil, fmt.Errorf("no key for %v", e)
	}

	var r resource.Resource
	// Check if this is a self-reference
	if sdc.isSelfReference(k.Component) {
		r = sdc
	} else {
		r, ok = vmodutils.FindDep(sdc.deps, k.Component)
		if !ok {
			return nil, nil, fmt.Errorf("no resource %s for %s", k.Component, e)
		}
	}

	cmd := map[string]interface{}{}

	if len(k.Args) > 0 {
		cmd, ok = k.Args[0].(map[string]interface{})
		if !ok {
			return nil, nil, fmt.Errorf("args wrong for %v %v %T", e, k.Args[0], k.Args[0])
		}
	}

	return r, cmd, nil
}

func (sdc *streamdeckComponent) getResourceAndCommandForDial(which int) (resource.Resource, string, error) {
	sdc.stateLock.Lock()
	defer sdc.stateLock.Unlock()

	for _, dc := range sdc.conf.Dials {
		if which != dc.Dial {
			continue
		}

		var r resource.Resource
		var ok bool
		// Check if this is a self-reference
		if sdc.isSelfReference(dc.Component) {
			r = sdc
		} else {
			r, ok = vmodutils.FindDep(sdc.deps, dc.Component)
			if !ok {
				return nil, "", fmt.Errorf("no resource %s", dc.Component)
			}
		}

		return r, dc.Command, nil
	}

	return nil, "", fmt.Errorf("no config for dial %d", which)
}

func (sdc *streamdeckComponent) handleKeyPress(ctx context.Context, s streamdeck.State, e streamdeck.Event, which int) error {
	k, err := sdc.getKeyConfig(which)
	if err != nil {
		return err
	}

	if k.snakeMethod() == "DoCommand" {
		r, cmd, err := sdc.getResourceAndCommandForKey(which, e)
		if err != nil {
			return err
		}

		res, err := r.DoCommand(ctx, cmd)
		if err != nil {
			return err
		}
		sdc.logger.Infof("event %v got result %v", e, res)
		return nil
	} else if k.snakeMethod() == "SetPosition" {
		s, err := sdc.findSwitch(k.Component)
		if err != nil {
			return err
		}

		n, err := sdc.findSwitchArg(*k)
		if err != nil {
			return err
		}

		return s.SetPosition(ctx, n, nil)

	} else {
		return fmt.Errorf("can't handle command %v", k.snakeMethod())
	}
}

func (sdc *streamdeckComponent) handleDialTurn(ctx context.Context, s streamdeck.State, which int) error {
	sdc.logger.Infof("handleDialTurn called which: %v state: %v", which, s.DialPos[which])
	r, c, err := sdc.getResourceAndCommandForDial(which)
	if err != nil {
		return err
	}

	// "SetPosition" on a switch drives the switch directly. Any other command,
	// including "SetPosition" on something that is not a switch, is the key of a
	// DoCommand call, as it was before dials could address switches.
	if c == "SetPosition" {
		if sw, ok := r.(toggleswitch.Switch); ok {
			return sw.SetPosition(ctx, uint32(s.DialPos[which]), nil)
		}
	}

	res, err := r.DoCommand(ctx, map[string]any{c: float64(s.DialPos[which])})
	if err != nil {
		return err
	}
	sdc.logger.Infof("res: %v", res)
	return nil
}

func (sdc *streamdeckComponent) HandleEvent(ctx context.Context, s streamdeck.State, e streamdeck.Event) error {
	sdc.logger.Infof("got event %v", e)

	switch e.Kind {
	case streamdeck.EventKeyPressed:
		return nil
	case streamdeck.EventKeyReleased:
		return sdc.handleKeyPress(ctx, s, e, e.Which)
	case streamdeck.EventDialTurn:
		return sdc.handleDialTurn(ctx, s, e.Which)
	}

	return fmt.Errorf("HandleEvent for %v not done", e)
}

func (sdc *streamdeckComponent) Name() resource.Name {
	return sdc.name
}

// startStateChecker redraws the deck once a second until Close.
func (sdc *streamdeckComponent) startStateChecker() {
	ctx, cancel := context.WithCancel(context.Background())
	sdc.stopStateChecker = cancel
	sdc.stateCheckerDone.Add(1)
	go func() {
		defer sdc.stateCheckerDone.Done()
		sdc.stateChecker(ctx)
	}()
}

func (sdc *streamdeckComponent) stateChecker(ctx context.Context) {
	for ctx.Err() == nil {
		sdc.configLock.Lock()
		err := sdc.redrawInLock(ctx)
		sdc.configLock.Unlock()
		if err != nil && ctx.Err() == nil {
			sdc.logger.Errorf("can't redraw: %v", err)
		}

		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// Close waits for any drawing in progress, because closing the device during a
// write frees memory the write is still using.
func (sdc *streamdeckComponent) Close(ctx context.Context) error {
	if sdc.stopStateChecker != nil {
		sdc.stopStateChecker()
		sdc.stateCheckerDone.Wait()
	}

	sdc.configLock.Lock()
	defer sdc.configLock.Unlock()
	if sdc.closed {
		return nil
	}
	sdc.closed = true

	return multierr.Combine(sdc.sd.ClearAllBtns(), sdc.sd.Close())
}

func (sdc *streamdeckComponent) Status(ctx context.Context) (map[string]interface{}, error) {
	return map[string]interface{}{}, nil
}

func (sdc *streamdeckComponent) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	// Check for set_page command
	if pageName, ok := cmd["set_page"].(string); ok {
		err := sdc.setPage(ctx, pageName)
		if err != nil {
			return nil, err
		}

		return map[string]interface{}{
			"success": true,
			"page":    pageName,
		}, nil
	}

	if updateData, ok := cmd["update_display"]; ok {
		updateMap, ok := updateData.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("update_display must be an object/map")
		}
		return sdc.handleUpdateDisplay(ctx, updateMap)
	}

	return nil, fmt.Errorf("unknown command, supported commands: set_page, update_display")
}

func (sdc *streamdeckComponent) setPage(ctx context.Context, pageName string) error {
	sdc.configLock.Lock()
	defer sdc.configLock.Unlock()

	if sdc.closed {
		return errClosed
	}

	// Validate the page exists
	keys, err := sdc.conf.GetKeysForPage(pageName)
	if err != nil {
		return err
	}

	// Clear all buttons
	err = sdc.sd.ClearAllBtns()
	if err != nil {
		return fmt.Errorf("failed to clear buttons: %w", err)
	}

	// Clear the current keys map
	sdc.stateLock.Lock()
	sdc.keys = map[int]KeyConfig{}
	sdc.stateLock.Unlock()

	// Update to the new page
	sdc.currentPage = pageName

	// Load the new keys
	return sdc.applyKeys(ctx, keys)
}

func (sdc *streamdeckComponent) handleUpdateDisplay(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	sdc.configLock.Lock()
	defer sdc.configLock.Unlock()

	if sdc.closed {
		return nil, errClosed
	}

	// Decode the command using mapstructure
	var updateCmd UpdateDisplayCommand
	if err := mapstructure.Decode(cmd, &updateCmd); err != nil {
		return nil, fmt.Errorf("failed to decode update_display command: %w", err)
	}

	updated := map[string]interface{}{}

	// Handle brightness update
	applyBrightness := func() error {
		if updateCmd.Brightness == nil {
			return nil
		}
		err := sdc.updateBrightness(*updateCmd.Brightness)
		if err != nil {
			return fmt.Errorf("failed to update brightness: %w", err)
		}
		sdc.conf.Brightness = *updateCmd.Brightness
		updated["brightness"] = *updateCmd.Brightness
		return nil
	}

	// With pages, brightness waits until the keys are accepted, so a rejected
	// update changes nothing. A flat config sets it first, as it always has.
	if !sdc.isPaged() {
		if err := applyBrightness(); err != nil {
			return nil, err
		}
	}

	// Handle key updates
	if updateCmd.Keys != nil {
		updatedKeys, err := sdc.handleKeyUpdates(ctx, updateCmd)
		if err != nil {
			return nil, err
		}
		updated["keys"] = updatedKeys
	}

	if sdc.isPaged() {
		if err := applyBrightness(); err != nil {
			return nil, err
		}
	}

	// Handle dial updates
	if updateCmd.Dials != nil {
		updatedDials := []int{}
		for dialNumStr, dialConfigMap := range updateCmd.Dials {
			dialNum := 0
			_, err := fmt.Sscanf(dialNumStr, "%d", &dialNum)
			if err != nil {
				return nil, fmt.Errorf("invalid dial number: %s", dialNumStr)
			}

			// Find existing dial config or create new one
			existingDial := DialConfig{Dial: dialNum}
			foundDial := false
			for _, dc := range sdc.conf.Dials {
				if dc.Dial == dialNum {
					existingDial = dc
					foundDial = true
					break
				}
			}

			// Apply updates using shared helper
			newDial, err := sdc.applyDialUpdate(existingDial, dialConfigMap)
			if err != nil {
				return nil, fmt.Errorf("failed to apply updates to dial %d: %w", dialNum, err)
			}
			newDial.Dial = dialNum

			// Update dial in config
			sdc.stateLock.Lock()
			if foundDial {
				for i := range sdc.conf.Dials {
					if sdc.conf.Dials[i].Dial == dialNum {
						sdc.conf.Dials[i] = newDial
						break
					}
				}
			} else {
				sdc.conf.Dials = append(sdc.conf.Dials, newDial)
			}
			sdc.stateLock.Unlock()

			updatedDials = append(updatedDials, dialNum)
		}

		updated["dials"] = updatedDials
	}

	if len(updated) == 0 {
		return nil, fmt.Errorf("no valid updates provided")
	}

	return updated, nil
}

func (sdc *streamdeckComponent) isPaged() bool {
	return len(sdc.conf.Pages) > 0
}

// keysOf returns the configured keys of a page, or the flat keys for "".
func (sdc *streamdeckComponent) keysOf(pageName string) []KeyConfig {
	if sdc.isPaged() {
		return sdc.conf.Pages[pageName]
	}
	return sdc.conf.Keys
}

// updateTarget picks the page an update_display applies to: the named page, or
// the one that is showing. A flat config has no pages and is addressed as "";
// a `page` sent to one is ignored, as it was before the field existed.
func (sdc *streamdeckComponent) updateTarget(page string) (string, error) {
	if !sdc.isPaged() {
		return "", nil
	}
	if page == "" {
		return sdc.currentPage, nil
	}
	if _, ok := sdc.conf.Pages[page]; !ok {
		return "", fmt.Errorf("page %s not found", page)
	}
	return page, nil
}

// upsertKey records a key in the config, on the given page when paged. The
// config is what gets redrawn on a page switch and on every reconfigure, so a
// change that isn't written here is lost.
func (sdc *streamdeckComponent) upsertKey(pageName string, k KeyConfig) {
	keys := sdc.keysOf(pageName)
	for i := range keys {
		if keys[i].Key == k.Key {
			keys[i] = k
			return
		}
	}
	if sdc.isPaged() {
		sdc.conf.Pages[pageName] = append(keys, k)
	} else {
		sdc.conf.Keys = append(sdc.conf.Keys, k)
	}
}

// handleKeyUpdates applies the keys of an update_display. Caller holds configLock.
//
// A flat config applies keys one at a time, as it always has. A paged config
// vets every key before applying any, so a rejected update changes nothing. A
// key on the page that is showing is drawn now; a key on any other page is only
// recorded, and is drawn when that page is shown.
func (sdc *streamdeckComponent) handleKeyUpdates(ctx context.Context, cmd UpdateDisplayCommand) ([]int, error) {
	pageName, err := sdc.updateTarget(cmd.Page)
	if err != nil {
		return nil, err
	}
	showing := pageName == sdc.currentPage
	pageKeys := sdc.keysOf(pageName)

	type planned struct {
		key  KeyConfig
		draw func() error
	}
	var plans []planned
	seen := map[int]bool{}

	commit := func(p planned) error {
		if showing {
			if err := p.draw(); err != nil {
				return fmt.Errorf("failed to update key %d: %w", p.key.Key, err)
			}
			sdc.setKey(p.key)
		}
		sdc.upsertKey(pageName, p.key)
		return nil
	}

	refs := make([]string, 0, len(cmd.Keys))
	for ref := range cmd.Keys {
		refs = append(refs, ref)
	}
	sort.Strings(refs) // so errors and commit order don't depend on map order

	updatedKeys := []int{}
	for _, ref := range refs {
		fields := cmd.Keys[ref]
		keyNum, err := resolveKeyRef(ref, pageKeys, !sdc.isPaged())
		if err != nil {
			return nil, err
		}

		var existing KeyConfig
		var hasExisting bool
		if showing {
			existing, hasExisting = sdc.keys[keyNum]
		} else {
			for _, k := range pageKeys {
				if k.Key == keyNum {
					existing, hasExisting = k, true
					break
				}
			}
			if !hasExisting {
				return nil, fmt.Errorf("page %s has no key %d; keys can only be added to the page that is showing", pageName, keyNum)
			}
		}
		if !hasExisting {
			existing = KeyConfig{Key: keyNum}
		}

		newKey, err := sdc.applyKeyUpdate(existing, fields)
		if err != nil {
			return nil, fmt.Errorf("failed to apply updates to key %d: %w", keyNum, err)
		}
		newKey.Key = keyNum

		if !sdc.isPaged() {
			err = sdc.updateKey(ctx, newKey)
			if err != nil {
				return nil, fmt.Errorf("failed to update key %d: %w", keyNum, err)
			}
			sdc.setKey(newKey)
			sdc.upsertKey(pageName, newKey)
			updatedKeys = append(updatedKeys, keyNum)
			continue
		}

		if seen[keyNum] {
			return nil, fmt.Errorf("key %d is addressed more than once", keyNum)
		}
		seen[keyNum] = true

		if n := sdc.ms.Conf.NumButtons(); keyNum < 0 || keyNum >= n {
			return nil, fmt.Errorf("invalid key number %d: the deck has keys 0 to %d", keyNum, n-1)
		}

		draw, err := sdc.renderKey(ctx, newKey)
		if err != nil {
			return nil, fmt.Errorf("failed to update key %d: %w", keyNum, err)
		}
		plans = append(plans, planned{newKey, draw})
		updatedKeys = append(updatedKeys, keyNum)
	}

	for _, p := range plans {
		if err := commit(p); err != nil {
			return nil, err
		}
	}
	return updatedKeys, nil
}
