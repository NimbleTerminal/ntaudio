// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package audiokit

import (
	"runtime"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"nimbleterminal.dev/booba"
	"nimbleterminal.dev/booba/actions/bubblehelp"
)

// InteractiveModel extends tea.Model with booba Terminal Action bindings (OSC 7501)
// and deterministic resource cleanup.
type InteractiveModel interface {
	tea.Model
	ActionContext() (string, []key.Binding)
	Close() error
}

// Bind constructs a bubbles/v2 key.Binding compatible with booba's action bar.
func Bind(k, helpKey, desc string) key.Binding {
	return key.NewBinding(key.WithKeys(k), key.WithHelp(helpKey, desc))
}

type keyMap struct {
	bindings []key.Binding
}

func (km keyMap) ShortHelp() []key.Binding {
	return km.bindings
}

func (km keyMap) FullHelp() [][]key.Binding {
	return [][]key.Binding{km.bindings}
}

// Run wraps m with bubblehelp (publishing OSC 7501 touch/click actions to
// BoobaTerminal) and executes it via booba.Run on native or js/wasm.
func Run(instance string, m InteractiveModel) error {
	defer m.Close()
	wrapped, err := bubblehelp.NewModel(m, func(tea.Model) bubblehelp.Description {
		ctx, bindings := m.ActionContext()
		return bubblehelp.Description{
			Context: ctx,
			Keys:    keyMap{bindings: bindings},
		}
	}, bubblehelp.ModelOptions{Instance: instance})
	if err != nil {
		return err
	}
	if runtime.GOOS == "js" {
		return booba.Run(wrapped, tea.WithoutSignalHandler())
	}
	return booba.Run(wrapped)
}
