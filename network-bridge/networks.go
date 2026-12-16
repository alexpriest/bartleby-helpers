package main

import (
	"context"

	"fmt"
	"sort"

	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/bridgev2"
)

// Network is one chat network this binary can carry. Each lives in its own file behind a build
// tag (net_<name>.go, `//go:build bridge_<name>`), so a network whose connector does not compile
// on a machine is simply left out, and `version` lists what this binary holds.
type Network struct {
	// Name is the --network value and the directory name under Networks/.
	Name string
	// New makes a fresh connector.
	New func() bridgev2.NetworkConnector
	// Configure adjusts the connector's example config (parsed into a map) before it is decoded.
	// It is where Bartleby's choices go: device names, sync limits, display name templates, and
	// secrets such as Telegram's api_id. It may be nil.
	Configure func(cfg map[string]any, secrets Secrets)
	// LoginFlows is the one sign-in way Bartleby offers, by the connector's flow ID, in order.
	// Alex, 2026-11-30: "all of them should be as simple and rock solid as possible". Nil
	// offers every flow the connector has (the test connector).
	LoginFlows []string
	// MarkUnread sets or clears "mark as unread" on the person's own account for a connector that
	// has no bridgev2.MarkedUnreadHandlingNetworkAPI of its own. Nil means the network cannot.
	MarkUnread func(ctx context.Context, client bridgev2.NetworkAPI, portal *bridgev2.Portal, unread bool) error
	// FetchGallery asks the network for every item of a shared post, by the post's address, for
	// a share stored before its gallery was kept. errNotGallery means the post has one item. Nil
	// means the network has no galleries.
	FetchGallery func(ctx context.Context, client bridgev2.NetworkAPI, postURL string) ([]GalleryRef, error)
	// ChatLabel names what kind of chat a portal is, from the connector's portal metadata, for a
	// network that has kinds the app shows: today only "marketplace" (Messenger). "" is an
	// ordinary chat. Nil means the network has none.
	ChatLabel func(metadata any) string
}

// chatLabelFor is the registered network's label for a portal, or "".
func chatLabelFor(network string, metadata any) string {
	if n := networks[network]; n != nil && n.ChatLabel != nil && metadata != nil {
		return n.ChatLabel(metadata)
	}
	return ""
}

// offeredFlows filters the connector's flows to the ones this network offers.
func (n *Network) offeredFlows(all []bridgev2.LoginFlow) []bridgev2.LoginFlow {
	if n.LoginFlows == nil {
		return all
	}
	var out []bridgev2.LoginFlow
	for _, id := range n.LoginFlows {
		for _, f := range all {
			if f.ID == id {
				out = append(out, f)
			}
		}
	}
	return out
}

// Secrets are the values a person supplies rather than the code: today only Telegram's API
// credentials (docs/network-bridge-spec.md, "--config").
type Secrets struct {
	TelegramAPIID   int    `json:"telegram_api_id"`
	TelegramAPIHash string `json:"telegram_api_hash"`
}

var networks = map[string]*Network{}

func registerNetwork(n *Network) {
	if _, dup := networks[n.Name]; dup {
		panic("network registered twice: " + n.Name)
	}
	networks[n.Name] = n
}

// compiledNetworks lists what this binary carries, sorted.
func compiledNetworks() []string {
	names := make([]string, 0, len(networks))
	for name := range networks {
		if name == testNetworkName {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// testNetworkName is the fake connector's name. It is registered only by the tests.
const testNetworkName = "fake"

// configureConnector decodes the connector's own example config with Bartleby's overrides, the
// way mxmain would decode the "network:" section of a config file. It returns why login is
// unavailable, or "" when the config is good.
func configureConnector(n *Network, conn bridgev2.NetworkConnector, secrets Secrets) (string, error) {
	example, data, _ := conn.GetConfig()
	if data == nil {
		return "", nil
	}
	cfg := map[string]any{}
	if example != "" {
		if err := yaml.Unmarshal([]byte(example), &cfg); err != nil {
			return "", fmt.Errorf("parse %s example config: %w", n.Name, err)
		}
	}
	if n.Configure != nil {
		n.Configure(cfg, secrets)
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return "", err
	}
	if err := yaml.Unmarshal(raw, data); err != nil {
		return "", fmt.Errorf("decode %s config: %w", n.Name, err)
	}
	if v, ok := conn.(bridgev2.ConfigValidatingNetwork); ok {
		if err := v.ValidateConfig(); err != nil {
			return err.Error(), nil
		}
	}
	return "", nil
}

// setPath sets a nested key in a config map, making intermediate maps as needed.
func setPath(cfg map[string]any, value any, path ...string) {
	m := cfg
	for _, k := range path[:len(path)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[k] = next
		}
		m = next
	}
	m[path[len(path)-1]] = value
}

// privateNetwork wraps a connector so that bridgev2 never sends a read receipt on its own.
//
// Meta and Signal set ImplicitReadReceipts, which tells bridgev2 to mark a chat read on the
// network every time the person sends into it. Bartleby's rule is that nothing is marked read
// unless Bartleby asks, and the helper never asks yet (docs/network-bridge-spec.md). The wrapper
// returns a copy of the connector's general capabilities with that one flag off.
type privateNetwork struct {
	bridgev2.NetworkConnector
}

func (p privateNetwork) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	caps := bridgev2.NetworkGeneralCapabilities{}
	if inner := p.NetworkConnector.GetCapabilities(); inner != nil {
		caps = *inner
	}
	caps.ImplicitReadReceipts = false
	return &caps
}

// The optional interfaces bridgev2 looks for on its Network field pass through to the connector.

func (p privateNetwork) Stop() {
	if s, ok := p.NetworkConnector.(bridgev2.StoppableNetwork); ok {
		s.Stop()
	}
}

var _ bridgev2.StoppableNetwork = privateNetwork{}
