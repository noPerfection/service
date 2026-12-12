package service

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/noPerfection/datatype"
	protocolClient "github.com/noPerfection/protocol/client"
	"github.com/noPerfection/protocol/message"
	"github.com/noPerfection/service/manager"
	"github.com/noPerfection/service/mushroom"
	"github.com/noPerfection/service/package_url"
	"github.com/noPerfection/topology"
	"github.com/noPerfection/topology/config"
)

func startInproc(tp topology.TopologyInterface, manager topology.NodeInterface, serviceURL mushroom.TopologyURL) ([]config.Service, error) {
	// serviceConfig is used to ensure ai extension, or to find the path to the inproc_topology.go
	serviceConfig, err := tp.Service(serviceURL.AsDereference().String())
	if err != nil {
		return nil, fmt.Errorf("topology.Service('%s'): %w", serviceURL.AsDereference().String(), err)
	}
	if serviceConfig.ModuleUrl == "" {
		return nil, fmt.Errorf("no mushroom url for service %q", serviceURL.AsDereference().String())
	}

	needToImport := make([]config.Service, 0)
	needToStart := make([]config.Service, 0)
	alreadyStarted := map[string]struct{}{}
	services, err := tp.Services()
	if err != nil {
		return nil, fmt.Errorf("topology.Services: %w", err)
	}
	topologyRunning, topologyErr := manager.IsServiceRunning(InprocTopologyServiceName)
	if topologyErr != nil {
		topologyRunning = false
	}
	for _, service := range services {
		if service.Name == serviceConfig.Name {
			continue
		}
		if !service.IsInproc() {
			continue
		}
		if service.Name == AiServiceName || service.Name == InprocTopologyServiceName {
			continue
		}
		if topologyRunning {
			if _, startErr := manager.StartService(service.Name); startErr == nil {
				needToStart = append(needToStart, service)
				alreadyStarted[service.Name] = struct{}{}
				continue
			} else if !strings.Contains(startErr.Error(), "not registered") {
				return needToStart, fmt.Errorf("manager.StartService(%q): %w", service.Name, startErr)
			}
		}
		pkgInfo, err := package_url.New(service.ModuleUrl)
		if err != nil {
			return nil, fmt.Errorf("package_url.New(%s): %w", service.ModuleUrl, err)
		}
		if pkgInfo.IsMain() {
			if err := pkgInfo.EnsureEditable(); err != nil {
				if errors.Is(err, package_url.ErrThirdPartyNotEditable) {
					return nil, fmt.Errorf("%w: fork %q and add a replace directive in go.mod to edit it locally", err, pkgInfo.ImportClause())
				}
				return nil, err
			}
			asLibInfo, exists, err := MainPackageToLibraryPackage(pkgInfo)
			if err != nil {
				return nil, err
			}
			if !exists {
				aiClient, err := ensureAiExtension(tp, manager, serviceConfig)
				if err != nil {
					return nil, fmt.Errorf("ensureAiExtension: %w", err)
				}
				if err := MainPackageToLibraryAI(aiClient, pkgInfo, asLibInfo); err != nil {
					return nil, fmt.Errorf("ai main package to library: %w", err)
				}
			}

			service.ModuleUrl = asLibInfo.String()
			if err := tp.SetService(service); err != nil {
				return nil, fmt.Errorf("topology.SetService(%q): %w", service.Name, err)
			}
			pkgInfo = asLibInfo

			// Find the main module, and update the hardcode module url to the library package url
			if err := SetHardcodedModuleURL(serviceConfig.ModuleUrl, service.Name, asLibInfo); err != nil {
				return nil, fmt.Errorf("SetHardcodedModuleURL(%q): %w: update module-url for %q to %q yourself in the host main package", service.Name, err, service.Name, asLibInfo.String())
			}
		}

		if importErr := IsInprocIncludedInMain(serviceConfig.ModuleUrl, pkgInfo); importErr != nil {
			if errors.Is(importErr, ErrNotImported) {
				needToImport = append(needToImport, service)
				continue
			}
			return nil, fmt.Errorf("IsInprocIncludedInMain(%q): %w", service.Name, importErr)
		}
		needToStart = append(needToStart, service)
	}
	if len(needToImport) == 0 && len(needToStart) > 0 && len(alreadyStarted) == len(needToStart) {
		return needToStart, nil
	}
	if len(needToStart) == 0 && len(needToImport) == 0 {
		return nil, nil
	}

	if _, err := tp.Service(InprocTopologyServiceName); err != nil {
		if _, err := tp.AddService(defaultInprocTopologyExtensionServiceConfig()); err != nil {
			return needToStart, fmt.Errorf("topology.AddService(%q): %w", InprocTopologyServiceName, err)
		}
	}
	if err := addInprocTopologyExtension(tp, &serviceConfig); err != nil {
		return needToStart, err
	}

	topologyVar := mainTopologyVarFromServiceConfig(serviceConfig)
	inprocFileEdited := false
	if len(needToStart) > 0 || topologyVar != "" {
		var updateErr error
		inprocFileEdited, updateErr = UpdateInprocTopology(serviceConfig.ModuleUrl, needToStart, topologyVar)
		if updateErr != nil {
			return needToStart, fmt.Errorf("UpdateInprocTopology: %w", updateErr)
		}
	}
	if inprocFileEdited {
		return needToStart, NeedToRerun("updated %s; please rebuild and re-run", inprocTopologyFilename)
	}

	topologyRunning, err = manager.IsServiceRunning(InprocTopologyServiceName)
	if err != nil {
		return needToStart, fmt.Errorf("manager.IsServiceRunning(%q): %w", InprocTopologyServiceName, err)
	}

	mainEdited := false
	if !topologyRunning {
		contains, err := HostMainSourceContains(serviceConfig.ModuleUrl, startInprocTopologyCall)
		if err != nil {
			return needToStart, fmt.Errorf("HostMainSourceContains: %w", err)
		}
		if contains {
			return needToStart, fmt.Errorf("%w: did you change %s?", ErrInprocTopologyPresentNotRunning, inprocTopologyFilename)
		}
		mainAnchorVar := mainAnchorVarFromServiceConfig(serviceConfig)
		mainEdited, err = EnsureStartInprocTopologyCall(serviceConfig.ModuleUrl, serviceConfig.Name, mainAnchorVar, topologyVar)
		if err != nil {
			return needToStart, fmt.Errorf("EnsureStartInprocTopologyCall: %w", err)
		}
	}

	switch {
	case mainEdited && len(needToImport) > 0:
		return needToStart, NeedToRerun("imported inproc services, generated %s, and added startInprocTopology() in %s; please rebuild and re-run", inprocTopologyFilename, serviceConfig.ModuleUrl)
	case mainEdited && len(needToImport) == 0:
		return needToStart, NeedToRerun("all inproc services are valid; added startInprocTopology() in %s; please rebuild and re-run", serviceConfig.ModuleUrl)
	case !mainEdited && len(needToImport) > 0:
		return needToStart, NeedToRerun("imported inproc services into %s / %s; please re-run the code", serviceConfig.ModuleUrl, inprocTopologyFilename)
	default:
		for _, service := range needToStart {
			if _, ok := alreadyStarted[service.Name]; ok {
				continue
			}
			if _, err := manager.StartService(service.Name); err != nil {
				return needToStart, fmt.Errorf("manager.StartService(%q): %w", service.Name, err)
			}
			running, err := manager.IsServiceRunning(service.Name, 10)
			if err != nil {
				return needToStart, fmt.Errorf("manager.IsServiceRunning(%q): %w", service.Name, err)
			}
			if !running {
				return needToStart, fmt.Errorf("inproc service %q is not running", service.Name)
			}
		}
		return needToStart, nil
	}
}

// stopInprocDeps stops inproc proxy and extension dependencies of serviceURL.
// The inproc topology extension owns the registered instances.
func stopInprocDeps(tp topology.TopologyInterface, serviceURL mushroom.TopologyURL) error {
	if tp == nil {
		return nil
	}
	serviceConfig, err := tp.Service(serviceURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", serviceURL, err)
	}
	stopped := map[string]struct{}{}
	var stopErr error
	stopLink := func(link string) {
		if link == "" {
			return
		}
		parsed, err := mushroom.Parse(link)
		if err != nil {
			stopErr = joinStopErrors(stopErr, err)
			return
		}
		dep, err := tp.Service(parsed.AsDereference().String())
		if err != nil || !dep.IsInproc() {
			return
		}
		if _, done := stopped[dep.Name]; done {
			return
		}
		stopped[dep.Name] = struct{}{}
		if err := stopRegisteredInprocService(dep.Name); err != nil {
			stopErr = joinStopErrors(stopErr, fmt.Errorf("stop inproc %q: %w", dep.Name, err))
		}
	}
	for _, dep := range serviceConfig.HandlerDeps {
		for _, proxy := range dep.Proxies {
			stopLink(proxy)
		}
		for _, extension := range dep.Extensions {
			stopLink(extension)
		}
	}
	for _, variant := range serviceConfig.Handlers {
		handler, ok := variant.AsIndependentHandler()
		if !ok {
			continue
		}
		for _, dep := range handler.CommandDeps {
			for _, proxy := range dep.Proxies {
				stopLink(proxy)
			}
			for _, extension := range dep.Extensions {
				stopLink(extension)
			}
		}
	}
	return stopErr
}

func stopRegisteredInprocService(name string) error {
	socket, err := protocolClient.New(DefaultInprocTopologyEndpoint.Id, DefaultInprocTopologyEndpoint.Port, protocolClient.ReplierType)
	if err != nil {
		return err
	}
	defer socket.Close()
	socket.Timeout(time.Second)
	socket.Attempt(1)
	reply, err := socket.Request(&message.Request{
		Command:    manager.StopService,
		Parameters: datatype.New().Set("service", name),
	})
	if err != nil {
		return err
	}
	if !reply.IsOK() {
		return fmt.Errorf("%s", reply.ErrorMessage())
	}
	return nil
}

// ensureAiExtension ensures that the ai extension is running and connected.
// If so, it returns the AiClient to connect to the ai extension.
func ensureAiExtension(tp topology.TopologyInterface, manager topology.NodeInterface, serviceConfig config.Service) (*AiClient, error) {
	aiServiceConfig, hasAiDep := getAiExtensionFromConfig(tp, serviceConfig)
	if !hasAiDep {
		return nil, fmt.Errorf("ai extension is not linked: call the SetHandlerDeps(service.Dependency{Name: service.ServiceManagerCategory, Extensions: []string{%q}})", AiServiceName)
	}

	running, err := manager.IsServiceRunning(aiServiceConfig.Name)
	if err != nil {
		return nil, fmt.Errorf("manager.IsServiceRunning(%q): %w", aiServiceConfig.Name, err)
	}
	if !running {
		return nil, fmt.Errorf("ai extension is not running: add ai, _ := service.NewAiService() in your main(), then call ai.Start()")
	}

	handler, err := aiServiceConfig.HandlerByCategory(DefaultHandlerCategory)
	if err != nil {
		return nil, fmt.Errorf("ai handler: %w", err)
	}
	indHandler, ok := handler.AsIndependentHandler()
	if !ok {
		return nil, fmt.Errorf("ai handler is not an independent handler")
	}

	client, err := NewAiClient(indHandler.Endpoint)
	if err != nil {
		return nil, err
	}
	return client, nil
}

func getAiExtensionFromConfig(tp topology.TopologyInterface, serviceConfig config.Service) (config.Service, bool) {
	for _, dep := range serviceConfig.HandlerDeps {
		if dep.Name != config.ServiceManagerCategory {
			continue
		}
		for _, link := range dep.Extensions {
			service, err := tp.Service(link)
			if err != nil {
				continue
			}
			if service.Name == AiServiceName {
				return service, true
			}
		}
		return config.Service{}, false
	}
	return config.Service{}, false
}

// addInprocTopologyExtension adds the inproc-topology handler dep when missing and saves topology.
func addInprocTopologyExtension(tp topology.TopologyInterface, serviceConfig *config.Service) error {
	if serviceConfig == nil {
		return fmt.Errorf("service config is nil")
	}
	link := inprocTopologyExtensionServiceLink()
	for i, dep := range serviceConfig.HandlerDeps {
		if dep.Name != config.ServiceManagerCategory {
			continue
		}
		for _, extension := range dep.Extensions {
			extensionLink, err := tp.GetLink(extension)
			if err != nil {
				return fmt.Errorf("topology.GetLink(%q): %w", extension, err)
			}
			extensionMushroomURL, err := mushroom.Parse(extensionLink)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", extensionLink, err)
			}
			svc, err := tp.Service(extensionMushroomURL.AsDereference().String())
			if err != nil {
				return fmt.Errorf("topology.Service(%q): %w", extension, err)
			}
			if svc.Name == InprocTopologyServiceName {
				return nil
			}
		}
		serviceConfig.HandlerDeps[i].Extensions = append(dep.Extensions, link)
		if err := tp.SetService(*serviceConfig); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", serviceConfig.Name, err)
		}
		return nil
	}

	serviceConfig.HandlerDeps = append(serviceConfig.HandlerDeps, config.DepService{
		Name:       config.ServiceManagerCategory,
		Extensions: []string{link},
	})
	if err := tp.SetService(*serviceConfig); err != nil {
		return fmt.Errorf("topology.SetService(%q): %w", serviceConfig.Name, err)
	}
	return nil
}

func cleanupInproc(tp topology.TopologyInterface, manager topology.NodeInterface, serviceURL mushroom.TopologyURL, needToStart []config.Service) error {
	serviceConfig, err := tp.Service(serviceURL.AsDereference().String())
	if err != nil {
		return fmt.Errorf("topology.Service('%s'): %w", serviceURL.AsDereference().String(), err)
	}
	if serviceConfig.ModuleUrl == "" {
		return fmt.Errorf("no mushroom url for service %q", serviceURL.AsDereference().String())
	}
	hostInfo, err := package_url.New(serviceConfig.ModuleUrl)
	if err != nil {
		return fmt.Errorf("package_url.New(%q): %w", serviceConfig.ModuleUrl, err)
	}
	if !hostInfo.IsMain() {
		return nil
	}

	registered, err := getInprocServices(serviceConfig.ModuleUrl)
	if err != nil {
		return fmt.Errorf("getInprocServices: %w", err)
	}

	wantNames := make(map[string]struct{}, len(needToStart))
	for _, svc := range needToStart {
		wantNames[svc.Name] = struct{}{}
	}

	needToRemove := make([]string, 0)
	for _, name := range registered {
		if name == "" {
			continue
		}
		svc, err := tp.Service(name)
		if err != nil {
			needToRemove = append(needToRemove, name)
			continue
		}
		if _, ok := wantNames[svc.Name]; !ok {
			needToRemove = append(needToRemove, svc.Name)
		}
	}

	if len(needToRemove) == 0 {
		return nil
	}

	inprocTopologyBackup, inprocTopologyFileExisted, err := readInprocTopologyFileContent(serviceConfig.ModuleUrl)
	if err != nil {
		return fmt.Errorf("readInprocTopologyFileContent: %w", err)
	}

	edited, err := RemoveInprocTopologyServices(serviceConfig.ModuleUrl, needToRemove)
	if err != nil {
		return fmt.Errorf("RemoveInprocTopologyServices: %w", err)
	}
	if !edited {
		return nil
	}

	remaining, err := getInprocServices(serviceConfig.ModuleUrl)
	if err != nil {
		return fmt.Errorf("getInprocServices: %w", err)
	}
	if len(remaining) == 0 {
		var failErr error

		topologyRunning, err := manager.IsServiceRunning(InprocTopologyServiceName)
		if err != nil {
			return fmt.Errorf("manager.IsServiceRunning(%q): %w", InprocTopologyServiceName, err)
		}
		if topologyRunning {
			if err := manager.StopService(InprocTopologyServiceName); err != nil {
				return fmt.Errorf("manager.StopService(%q): %w", InprocTopologyServiceName, err)
			}
		}

		if failErr = removeInprocTopologyExtension(tp, &serviceConfig); failErr != nil {
			goto rollbackInprocTeardown
		}

		if failErr = tp.RemoveService(InprocTopologyServiceName); failErr != nil {
			goto rollbackInprocTeardown
		}

		if failErr = DeleteInprocTopologyFile(serviceConfig.ModuleUrl); failErr != nil {
			goto rollbackInprocTeardown
		}

		if _, failErr = RemoveStartInprocTopologyCall(serviceConfig.ModuleUrl); failErr != nil {
			goto rollbackInprocTeardown
		}
		return NeedToRerun("removed %s and inproc-topology wiring; please rebuild and re-run", inprocTopologyFilename)

	rollbackInprocTeardown:
		if err := restoreInprocTopologyFileContent(serviceConfig.ModuleUrl, inprocTopologyBackup, inprocTopologyFileExisted); err != nil {
			return fmt.Errorf("%w: rollback restoreInprocTopologyFileContent: %w", failErr, err)
		}
		return failErr
	}
	return NeedToRerun("reconciled %s; please rebuild and re-run", inprocTopologyFilename)
}

func removeInprocTopologyExtension(tp topology.TopologyInterface, serviceConfig *config.Service) error {
	if serviceConfig == nil {
		return fmt.Errorf("service config is nil")
	}
	updated := false
	for i, dep := range serviceConfig.HandlerDeps {
		if dep.Name != config.ServiceManagerCategory {
			continue
		}
		filtered := make([]string, 0, len(dep.Extensions))
		for _, extension := range dep.Extensions {
			extensionLink, err := tp.GetLink(extension)
			if err != nil {
				return fmt.Errorf("topology.GetLink(%q): %w", extension, err)
			}
			extensionMushroomURL, err := mushroom.Parse(extensionLink)
			if err != nil {
				return fmt.Errorf("mushroom.Parse(%q): %w", extensionLink, err)
			}
			svc, err := tp.Service(extensionMushroomURL.AsDereference().String())
			if err != nil {
				filtered = append(filtered, extension)
				continue
			}
			if svc.Name == InprocTopologyServiceName {
				updated = true
				continue
			}
			filtered = append(filtered, extension)
		}
		if !updated {
			return nil
		}
		serviceConfig.HandlerDeps[i].Extensions = filtered
		if err := tp.SetService(*serviceConfig); err != nil {
			return fmt.Errorf("topology.SetService(%q): %w", serviceConfig.Name, err)
		}
		return nil
	}
	return nil
}
func mainAnchorVarFromServiceConfig(serviceConfig config.Service) string {
	return serviceStringParameter(serviceConfig, config.MainAnchorVarParameter)
}

func mainTopologyVarFromServiceConfig(serviceConfig config.Service) string {
	return serviceStringParameter(serviceConfig, config.MainTopologyVarParameter)
}

func serviceStringParameter(serviceConfig config.Service, key string) string {
	if serviceConfig.Parameters == nil {
		return ""
	}
	raw, ok := serviceConfig.Parameters[key]
	if !ok || raw == nil {
		return ""
	}
	value, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}
