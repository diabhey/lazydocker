package gui

import (
	"context"
	"time"

	"github.com/jesseduffield/lazydocker/pkg/commands"
	"github.com/jesseduffield/lazydocker/pkg/gui/presentation"
	"github.com/jesseduffield/lazydocker/pkg/tasks"
)

const netMapFrameInterval = 250 * time.Millisecond

// renderNetMap shows the live network map in the main panel. selected node IDs
// are highlighted; a non-empty network limits the map to that network.
func (gui *Gui) renderNetMap(selected map[string]bool, network string) tasks.TaskFunc {
	frame := 0
	return gui.NewTickerTask(TickerTaskOpts{
		Duration: netMapFrameInterval,
		Before:   func(ctx context.Context) { gui.clearMainView() },
		Func: func(ctx context.Context, notifyStopped chan struct{}) {
			frame++
			content := presentation.RenderNetMap(presentation.NetMapView{
				Snapshot: gui.netMap.Snapshot(),
				Width:    gui.Views.Main.Width(),
				Selected: selected,
				Network:  network,
				Frame:    frame,
				Now:      time.Now(),
			})
			gui.reRenderStringMain(content)
		},
		Wrap:       false,
		Autoscroll: false,
	})
}

func (gui *Gui) renderProjectNetMap(_ *commands.Project) tasks.TaskFunc {
	return gui.renderNetMap(nil, "")
}

func (gui *Gui) renderContainerNetMap(container *commands.Container) tasks.TaskFunc {
	return gui.renderNetMap(map[string]bool{container.ID: true}, "")
}

func (gui *Gui) renderServiceNetMap(service *commands.Service) tasks.TaskFunc {
	selected := map[string]bool{}
	if service.Container != nil {
		selected[service.Container.ID] = true
	}
	return gui.renderNetMap(selected, "")
}

func (gui *Gui) renderNetworkNetMap(network *commands.Network) tasks.TaskFunc {
	return gui.renderNetMap(nil, network.Name)
}
