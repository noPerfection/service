package service

import (
	"errors"
	"fmt"
	"strings"

	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

type ipcLifecycle struct {
	topology topology.TopologyInterface
	manager  topology.NodeInterface
	started  map[string]struct{}
}

func (lifecycle *ipcLifecycle) stopOwnedIpcServices(owner config.Service) error {
	if lifecycle == nil || lifecycle.topology == nil || lifecycle.manager == nil {
		return nil
	}
	stoppedRefs := make(map[string]struct{})
	return lifecycle.stopIpcDepsFor(owner, stoppedRefs)
}

func (lifecycle *ipcLifecycle) stopIpcDepsFor(serviceConfig config.Service, stoppedRefs map[string]struct{}) error {
	for _, dep := range serviceConfig.HandlerDeps {
		for _, proxy := range dep.Proxies {
			if err := lifecycle.stopIpcService(proxy, stoppedRefs); err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Proxies[%q]: %w", dep.Name, proxy, err)
			}
		}
		for _, extension := range dep.Extensions {
			if err := lifecycle.stopIpcService(extension, stoppedRefs); err != nil {
				return fmt.Errorf("HandlerDeps[name: %q].Extensions[%q]: %w", dep.Name, extension, err)
			}
		}
	}

	for _, variant := range serviceConfig.Handlers {
		handler, ok := variant.AsIndependentHandler()
		if !ok {
			continue
		}
		for _, dep := range handler.CommandDeps {
			for _, proxy := range dep.Proxies {
				if err := lifecycle.stopIpcService(proxy, stoppedRefs); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Proxies[%q]: %w", handler.Category, dep.Name, proxy, err)
				}
			}
			for _, extension := range dep.Extensions {
				if err := lifecycle.stopIpcService(extension, stoppedRefs); err != nil {
					return fmt.Errorf("Handlers[category: %q].CommandDeps[name: %q].Extensions[%q]: %w", handler.Category, dep.Name, extension, err)
				}
			}
		}
	}

	return nil
}

func (lifecycle *ipcLifecycle) stopIpcService(url string, stoppedRefs map[string]struct{}) error {
	if url == "" {
		return fmt.Errorf("dep mushroom url is empty")
	}
	// An ara manager link is another service's manager, not an ipc child of this process.
	if strings.Contains(url, manager.AraManagerSubstrateURL) {
		return nil
	}

	link, err := lifecycle.topology.GetLink(url)
	if err != nil {
		return fmt.Errorf("topology.GetLink(%q): %w", url, err)
	}
	mushroomURL, err := mushroom.Parse(link)
	if err != nil {
		return fmt.Errorf("mushroom.Parse(%q): %w", link, err)
	}

	depService, err := lifecycle.topology.Service(mushroomURL.AsDereference().String())
	if err != nil {
		return err
	}
	if _, done := stoppedRefs[depService.Name]; done {
		return nil
	}
	stoppedRefs[depService.Name] = struct{}{}

	if depService.IsIpc() && lifecycle.started != nil {
		if _, started := lifecycle.started[depService.Name]; started {
			if err := lifecycle.manager.StopService(depService.Name); err != nil && !ipcStopCanKillProcess(err) {
				return fmt.Errorf("manager.StopService(%q): %w", depService.Name, err)
			}
		}
	}

	return lifecycle.stopIpcDepsFor(depService, stoppedRefs)
}

// ipcStopCanKillProcess reports a remote handler stop that did not land.
// The spawned process is still stopped by StopAllSpawnedProcesses.
func ipcStopCanKillProcess(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "security not yet established") ||
		strings.Contains(msg, "request-timeout") ||
		strings.Contains(msg, "connection refused")
}

func markIpcStarted(started map[string]struct{}, name string) map[string]struct{} {
	if started == nil {
		started = make(map[string]struct{})
	}
	started[name] = struct{}{}
	return started
}

func joinStopErrors(values ...error) error {
	var stopErr error
	for _, err := range values {
		if err != nil {
			stopErr = errors.Join(stopErr, err)
		}
	}
	return stopErr
}

//--------------------------------------------------------------------------------
//
// Service calls the following function to manage IPC protocol based dependencies
//
//--------------------------------------------------------------------------------

// startIpcServices starts IPC services this service depends on.
func startIpcServices(tp topology.TopologyInterface, manager topology.NodeInterface, ipcStarted map[string]struct{}, serviceURL mushroom.TopologyURL) error {
	serviceConfig, err := tp.Service(serviceURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", serviceURL, err)
	}

	startedRefs := make(map[string]struct{})
	return startIpcServicesFor(tp, manager, ipcStarted, serviceConfig, startedRefs)
}

func startIpcService(tp topology.TopologyInterface, manager topology.NodeInterface, ipcStarted map[string]struct{}, url string, startedRefs map[string]struct{}) error {
	if url == "" {
		return fmt.Errorf("dep mushroom url is empty")
	}
	mushroomURL, err := mushroom.Parse(url)
	if err != nil {
		return fmt.Errorf("mushroom.Parse('%s'): %w", url, err)
	}

	depService, err := tp.Service(mushroomURL.AsDereference().String())
	if err != nil {
		if errors.Is(err, config.ErrServiceNotFound) {
			return nil
		}
		return fmt.Errorf("topology.Service('%s'): %w", mushroomURL.AsDereference().String(), err)
	}
	if _, done := startedRefs[depService.Name]; done {
		return nil
	}
	startedRefs[depService.Name] = struct{}{}

	if err := startIpcServicesFor(tp, manager, ipcStarted, depService, startedRefs); err != nil {
		return fmt.Errorf("service %q ipc deps: %w", depService.Name, err)
	}
	if !depService.IsIpc() {
		return nil
	}
	if len(depService.StartCommand) == 0 {
		return fmt.Errorf("service '%s' has no start command given", depService.Name)
	}

	derefURL := mushroomURL.AsDereference().String()
	running, err := manager.IsServiceRunning(derefURL)
	if err != nil {
		if errors.Is(err, message.ErrAccessDenied) {
			return nil
		}
		return fmt.Errorf("manager.IsServiceRunning('%s'): %w", depService.Name, err)
	}
	if running {
		return nil
	}
	if _, err := manager.StartService(depService.Name); err != nil {
		return fmt.Errorf("manager.StartService('%s'): %w", depService.Name, err)
	}
	ipcStarted = markIpcStarted(ipcStarted, depService.Name)
	running, err = manager.IsServiceRunning(derefURL, 10)
	if err != nil {
		if errors.Is(err, message.ErrAccessDenied) {
			return nil
		}
		return fmt.Errorf("manager.IsServiceRunning('%s'): %w", depService.Name, err)
	}
	if !running {
		return fmt.Errorf("service %q did not become running after start", depService.Name)
	}
	return nil
}

func startIpcServicesFor(tp topology.TopologyInterface, manager topology.NodeInterface, ipcStarted map[string]struct{}, serviceConfig config.Service, startedRefs map[string]struct{}) error {
	for _, dep := range serviceConfig.HandlerDeps {
		for _, proxy := range dep.Proxies {
			link, err := tp.GetLink(proxy)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", proxy, err)
			}
			if err := startIpcService(tp, manager, ipcStarted, link, startedRefs); err != nil {
				return fmt.Errorf("startIpcService(handlerDep: %q, proxy: %q): %w", dep.Name, proxy, err)
			}
		}
		for _, extension := range dep.Extensions {
			link, err := tp.GetLink(extension)
			if err != nil {
				return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
			}
			if err := startIpcService(tp, manager, ipcStarted, link, startedRefs); err != nil {
				return fmt.Errorf("startIpcService(handlerDep: %q, extension: %q): %w", dep.Name, extension, err)
			}
		}
	}

	for _, variant := range serviceConfig.Handlers {
		handler, ok := variant.AsIndependentHandler()
		if !ok {
			continue
		}
		for _, dep := range handler.CommandDeps {
			for _, proxy := range dep.Proxies {
				link, err := tp.GetLink(proxy)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", proxy, err)
				}
				if err := startIpcService(tp, manager, ipcStarted, link, startedRefs); err != nil {
					return fmt.Errorf("startIpcService(handler: %s, command: %q, proxy: %q: %w", handler.Category, dep.Name, proxy, err)
				}
			}
			for _, extension := range dep.Extensions {
				link, err := tp.GetLink(extension)
				if err != nil {
					return fmt.Errorf("topology.GetLink('%s'): %w", extension, err)
				}
				if err := startIpcService(tp, manager, ipcStarted, link, startedRefs); err != nil {
					return fmt.Errorf("startIpcService(handler: %q, command: %q, extension %q): %w", handler.Category, dep.Name, extension, err)
				}
			}
		}
	}

	return nil
}

func stopIpcServices(tp topology.TopologyInterface, manager topology.NodeInterface, ipcStarted map[string]struct{}, serviceURL mushroom.TopologyURL) error {
	serviceConfig, err := tp.Service(serviceURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", serviceURL, err)
	}

	lifecycle := &ipcLifecycle{
		topology: tp,
		manager:  manager,
		started:  ipcStarted,
	}
	return lifecycle.stopOwnedIpcServices(serviceConfig)
}
