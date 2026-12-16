/*
Copyright 2022.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package webhook

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/go-logr/logr"
	kmmv1beta1 "github.com/kubernetes-sigs/kernel-module-management/api/v1beta1"
	"github.com/kubernetes-sigs/kernel-module-management/internal/config"
	"github.com/kubernetes-sigs/kernel-module-management/internal/constants"
	"github.com/kubernetes-sigs/kernel-module-management/internal/controllers"
	"github.com/kubernetes-sigs/kernel-module-management/internal/version"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// maxCombinedLength is the maximum combined length of Module name and namespace when the version field is set.
// 63 (max label key length after slash) - len("version-schedule-pod..") = 41
const maxCombinedLength = 41

type ModuleValidator struct {
	client       client.Client
	configReader client.Reader
	configMap    types.NamespacedName
	logger       logr.Logger
	kubeVersion  *version.KubeVersion
}

func NewModuleValidator(logger logr.Logger, kubeVersion *version.KubeVersion, clnt client.Client) *ModuleValidator {
	return &ModuleValidator{client: clnt, logger: logger, kubeVersion: kubeVersion}
}

func (m *ModuleValidator) SetupWebhookWithManager(mgr ctrl.Manager, configMap types.NamespacedName) error {
	// Read the latest override directly without starting a ConfigMap informer.
	m.configReader = mgr.GetAPIReader()
	m.configMap = configMap

	// controller-runtime will set the path to `validate-<group>-<version>-<resource> so we
	// need to make sure it is set correctly in the +kubebuilder annotation below.
	return ctrl.NewWebhookManagedBy(mgr).
		For(&kmmv1beta1.Module{}).
		WithValidator(m).
		Complete()
}

//+kubebuilder:webhook:path=/validate-kmm-sigs-x-k8s-io-v1beta1-module,mutating=false,failurePolicy=fail,sideEffects=None,groups=kmm.sigs.x-k8s.io,resources=modules,verbs=create;update,versions=v1beta1,name=vmodule.kb.io,admissionReviewVersions=v1

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (m *ModuleValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	mod, ok := obj.(*kmmv1beta1.Module)
	if !ok {
		return nil, fmt.Errorf("bad type for the object; expected %T, got %T", mod, obj)
	}

	m.logger.Info("Validating Module creation", "name", mod.Name, "namespace", mod.Namespace)

	if err := m.validateNamespace(ctx, mod.Namespace); err != nil {
		return nil, err
	}

	warnings, err := validateModule(mod, m.kubeVersion)
	if err != nil {
		return warnings, err
	}
	if err := m.validateDeviceClassOwnership(ctx, mod); err != nil {
		return warnings, err
	}
	return warnings, m.validateDRAHealthCheckPortConflict(ctx, mod)
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (m *ModuleValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldMod, ok := oldObj.(*kmmv1beta1.Module)
	if !ok {
		return nil, fmt.Errorf("bad type for the old object; expected %T, got %T", oldMod, oldObj)
	}

	newMod, ok := newObj.(*kmmv1beta1.Module)
	if !ok {
		return nil, fmt.Errorf("bad type for the new object; expected %T, got %T", newMod, newObj)
	}

	m.logger.Info("Validating Module update", "name", oldMod.Name, "namespace", oldMod.Namespace)

	if err := m.validateNamespace(ctx, newMod.Namespace); err != nil {
		return nil, err
	}

	if oldObj != nil && oldMod.Spec.ModuleLoader != nil && newMod.Spec.ModuleLoader != nil {
		if (oldMod.Spec.ModuleLoader.Container.Version == "" && newMod.Spec.ModuleLoader.Container.Version != "") ||
			(oldMod.Spec.ModuleLoader.Container.Version != "" && newMod.Spec.ModuleLoader.Container.Version == "") {
			return nil, errors.New("cannot update to or from an empty version; please delete the Module and create it again")
		}
	}

	// Adding or removing spec.moduleLoader is not a supported update. On a DRA or
	// device-plugin Module it leaves two DaemonSets competing for the same driver.
	// On a Module that only has a loader, removing it is the same as deleting the
	// Module, and adding a loader to an empty Module is not a useful transition.
	oldHasLoader := oldMod.Spec.ModuleLoader != nil
	newHasLoader := newMod.Spec.ModuleLoader != nil
	if oldHasLoader != newHasLoader {
		return nil, errors.New("cannot add or remove spec.moduleLoader; please delete the Module and create it again")
	}

	// Renaming the driver stops matching the claims allocated under the old name, and dropping
	// spec.dra then putting it back is how a rename would otherwise get through.
	if oldMod.Spec.DRA != nil {
		if newMod.Spec.DRA == nil {
			return nil, errors.New("spec.dra cannot be removed; delete the Module once no ResourceClaim consumer is left")
		}
		if oldMod.Spec.DRA.DriverName != newMod.Spec.DRA.DriverName {
			return nil, errors.New("spec.dra.driverName is immutable; delete the Module once no ResourceClaim consumer is left")
		}
	}

	warnings, err := validateModule(newMod, m.kubeVersion)
	if err != nil {
		return warnings, err
	}
	if err := m.validateDeviceClassOwnership(ctx, newMod); err != nil {
		return warnings, err
	}
	return warnings, m.validateDRAHealthCheckPortConflict(ctx, newMod)
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (m *ModuleValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	return nil, NotImplemented
}

func (m *ModuleValidator) validateNamespace(ctx context.Context, namespace string) error {
	// The hub reuses Module validation for the embedded spec of a cluster-scoped ManagedClusterModule.
	if m.configReader == nil {
		return nil
	}
	allowed, err := config.ReadAllowedNamespaces(ctx, m.configReader, m.configMap)
	if err != nil {
		m.logger.Error(err, "Cannot read allowedNamespaces", "configMap", m.configMap)
		return apierrors.NewInternalError(fmt.Errorf("cannot read allowedNamespaces from ConfigMap %s", m.configMap))
	}
	if len(allowed) != 0 && !slices.Contains(allowed, namespace) {
		return fmt.Errorf("namespace %q is not in KMM's allowedNamespaces", namespace)
	}
	return nil
}

// validateDeviceClassOwnership rejects a Module whose spec.dra.deviceClasses names a
// cluster-scoped DeviceClass that already exists and is not labeled as this Module.
// That covers another Module's labels and a DeviceClass created by something else.
// A nil client skips the lookup (hub ManagedClusterModule validation; DeviceClasses live on the spoke).
// A Module that is already being deleted is skipped: removing the DRA finalizer is an
// update, and rejecting it would leave the Module stuck Terminating.
func (m *ModuleValidator) validateDeviceClassOwnership(ctx context.Context, mod *kmmv1beta1.Module) error {
	if m.client == nil || mod.Spec.DRA == nil || !mod.DeletionTimestamp.IsZero() {
		return nil
	}

	for _, desired := range mod.Spec.DRA.DeviceClasses {
		dc := &resourcev1.DeviceClass{}
		err := m.client.Get(ctx, types.NamespacedName{Name: desired.Name}, dc)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to get DeviceClass %s: %v", desired.Name, err)
		}

		ownerName := dc.Labels[constants.ModuleNameLabel]
		ownerNS := dc.Labels[constants.ModuleNamespaceLabel]
		if ownerName != mod.Name || ownerNS != mod.Namespace {
			return fmt.Errorf("DeviceClass %s already exists, and is not owned by Module", desired.Name)
		}
	}

	return nil
}

func effectiveDRAHealthCheckPort(dra *kmmv1beta1.DRASpec) int32 {
	if dra != nil && dra.HealthCheckPort != nil {
		return *dra.HealthCheckPort
	}
	return controllers.DRAHealthcheckPort
}

// validateDRAHealthCheckPortConflict rejects a Module whose effective DRA health-check
// port is already used by another Module with spec.dra. An omitted healthCheckPort is
// 51515. A nil client skips the lookup (hub). A Module that is already being deleted
// is skipped so finalizer removal is not blocked.
func (m *ModuleValidator) validateDRAHealthCheckPortConflict(ctx context.Context, mod *kmmv1beta1.Module) error {
	if m.client == nil || mod.Spec.DRA == nil || !mod.DeletionTimestamp.IsZero() {
		return nil
	}

	list := &kmmv1beta1.ModuleList{}
	if err := m.client.List(ctx, list); err != nil {
		return fmt.Errorf("failed to list Modules: %v", err)
	}

	port := effectiveDRAHealthCheckPort(mod.Spec.DRA)
	for _, other := range list.Items {
		if other.Spec.DRA == nil {
			continue
		}
		if other.Name == mod.Name && other.Namespace == mod.Namespace {
			continue
		}
		if !other.DeletionTimestamp.IsZero() {
			continue
		}
		if effectiveDRAHealthCheckPort(other.Spec.DRA) == port {
			return fmt.Errorf(
				"spec.dra.healthCheckPort %d is already used by Module %s/%s",
				port, other.Namespace, other.Name,
			)
		}
	}

	return nil
}

func validateModule(mod *kmmv1beta1.Module, kubeVersion *version.KubeVersion) (admission.Warnings, error) {
	nameLength := len(mod.Name + mod.Namespace)

	if nameLength > maxCombinedLength {
		return nil, fmt.Errorf(
			"module name and namespace have a combined length of %d characters, which exceeds the maximum of %d when version is set",
			nameLength,
			maxCombinedLength,
		)
	}

	if err := validateTolerations(mod.Spec.Tolerations); err != nil {
		return nil, fmt.Errorf("failed to validate Module's tolerations: %v", err)
	}

	if err := validateDRA(mod, kubeVersion); err != nil {
		return nil, fmt.Errorf("failed to validate DRA: %v", err)
	}

	if mod.Spec.DRA != nil {
		if err := validateHostPathVolumes("spec.dra", mod.Spec.DRA.Volumes); err != nil {
			return nil, fmt.Errorf("failed to validate DRA volumes: %v", err)
		}
	}

	if mod.Spec.DevicePlugin != nil {
		if err := validateHostPathVolumes("spec.devicePlugin", mod.Spec.DevicePlugin.Volumes); err != nil {
			return nil, fmt.Errorf("failed to validate device plugin volumes: %v", err)
		}

		if mod.Spec.DevicePlugin.InitContainer != nil {
			if mod.Spec.DevicePlugin.InitContainer.StartupProbe != nil {
				return nil, fmt.Errorf("spec.devicePlugin.initContainer.startupProbe is not supported")
			}
			if mod.Spec.DevicePlugin.InitContainer.LivenessProbe != nil {
				return nil, fmt.Errorf("spec.devicePlugin.initContainer.livenessProbe is not supported")
			}
		}
	}

	if mod.Spec.ModuleLoader == nil {
		// If ModuleLoader is nil, there is no need to validate related fields
		return nil, nil
	}

	if err := validateModuleLoaderContainerSpec(mod.Spec.ModuleLoader.Container); err != nil {
		return nil, fmt.Errorf("failed to validate kernel mappings: %v", err)
	}

	if err := validateModprobe(mod.Spec.ModuleLoader.Container.Modprobe); err != nil {
		return nil, fmt.Errorf("failed to validate modprobe: %v", err)
	}

	return nil, validateFilesToSign(mod.Spec.ModuleLoader.Container)
}

func validateDRA(mod *kmmv1beta1.Module, kubeVersion *version.KubeVersion) error {
	if mod.Spec.DRA == nil {
		return nil
	}

	// Skip version gating when kubeVersion is nil (e.g. hub webhook validating
	// a ManagedClusterModule — the spoke's own webhook will enforce its version).
	if kubeVersion != nil && !kubeVersion.AtLeast(constants.MinKubeMajorForDRA, constants.MinKubeMinorForDRA) {
		return fmt.Errorf(
			"spec.dra requires Kubernetes %d.%d or later; current cluster version is %d.%d",
			constants.MinKubeMajorForDRA, constants.MinKubeMinorForDRA, kubeVersion.Major, kubeVersion.Minor,
		)
	}

	driverName := mod.Spec.DRA.DriverName
	if driverName == "" {
		return errors.New("spec.dra.driverName is required")
	}

	if errs := validation.IsDNS1123Subdomain(driverName); len(errs) > 0 {
		return fmt.Errorf("spec.dra.driverName %q is not a valid DNS subdomain: %s", driverName, strings.Join(errs, "; "))
	}

	seen := sets.New[string]()
	for i, dc := range mod.Spec.DRA.DeviceClasses {
		if dc.Name == "" {
			return fmt.Errorf("spec.dra.deviceClasses[%d].name is required", i)
		}

		if errs := validation.IsDNS1123Subdomain(dc.Name); len(errs) > 0 {
			return fmt.Errorf("spec.dra.deviceClasses[%d].name %q is not a valid DNS subdomain: %s", i, dc.Name, strings.Join(errs, "; "))
		}

		if seen.Has(dc.Name) {
			return fmt.Errorf("spec.dra.deviceClasses[%d].name %q is a duplicate", i, dc.Name)
		}
		seen.Insert(dc.Name)
	}

	if mod.Spec.DRA.InitContainer != nil {
		if mod.Spec.DRA.InitContainer.StartupProbe != nil {
			return fmt.Errorf("spec.dra.initContainer.startupProbe is not supported")
		}
		if mod.Spec.DRA.InitContainer.LivenessProbe != nil {
			return fmt.Errorf("spec.dra.initContainer.livenessProbe is not supported")
		}
	}

	return nil
}

var allowedHostPathPrefixes = []string{"/dev", "/sys", "/var", "/opt", "/run"}

func isAllowedHostPath(hostPath string) bool {
	p := filepath.Clean(hostPath)
	for _, prefix := range allowedHostPathPrefixes {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

func validateHostPathVolumes(fieldPath string, volumes []corev1.Volume) error {
	for i, vol := range volumes {
		if vol.HostPath != nil && !isAllowedHostPath(vol.HostPath.Path) {
			return fmt.Errorf(
				"%s.volumes[%d]: hostPath %q is not allowed; only /dev, /sys, /var, /opt and /run paths are permitted",
				fieldPath, i, vol.HostPath.Path,
			)
		}
	}

	return nil
}

func validateImageFormat(img string) error {

	if !strings.Contains(img, ":") && !strings.Contains(img, "@") {
		return fmt.Errorf("container image must explicitely set a tag or digest; got: %s", img)
	}

	return nil
}

func validateModuleLoaderContainerSpec(container kmmv1beta1.ModuleLoaderContainerSpec) error {

	if container.InTreeModulesToRemove != nil && container.InTreeModuleToRemove != "" { //nolint:staticcheck
		return fmt.Errorf("only one of the Container's fields: InTreeModulesToRemove or InTreeModuleToRemove can be defined")
	}

	if contImg := container.ContainerImage; contImg != "" {
		if err := validateImageFormat(contImg); err != nil {
			return fmt.Errorf("failed to validate image format: %v", err)
		}
	}

	for idx, km := range container.KernelMappings {
		if km.Regexp != "" && km.Literal != "" {
			return fmt.Errorf("regexp and literal are mutually exclusive properties at kernelMappings[%d]", idx)
		}

		if km.Regexp == "" && km.Literal == "" {
			return fmt.Errorf("regexp or literal must be set at kernelMappings[%d]", idx)
		}

		if _, err := regexp.Compile(km.Regexp); err != nil {
			return fmt.Errorf("invalid regexp at index %d: %v", idx, err)
		}

		if kmImg := km.ContainerImage; kmImg == "" {
			if container.ContainerImage == "" {
				return fmt.Errorf("missing spec.moduleLoader.container.kernelMappings[%d].containerImage", idx)
			}
		} else if err := validateImageFormat(kmImg); err != nil {
			return fmt.Errorf("failed to validate image format: %v", err)
		}

		if km.InTreeModulesToRemove != nil && km.InTreeModuleToRemove != "" { //nolint:staticcheck
			return fmt.Errorf("only one of the KernelMapping fields: InTreeModulesToRemove or InTreeModuleToRemove can be defined")
		}

		if (km.InTreeModulesToRemove != nil && container.InTreeModuleToRemove != "") || //nolint:staticcheck
			(km.InTreeModuleToRemove != "" && container.InTreeModulesToRemove != nil) { //nolint:staticcheck
			return fmt.Errorf("only one type if field (InTreeModuleToRemove or InTreeModulesToRemove) can be defined in KenrelMapping or Container")
		}
	}

	return nil
}

func validateModprobe(modprobe kmmv1beta1.ModprobeSpec) error {
	moduleName := modprobe.ModuleName
	moduleNameDefined := moduleName != ""
	rawLoadArgsDefined := modprobe.RawArgs != nil && len(modprobe.RawArgs.Load) > 0
	rawUnloadArgsDefined := modprobe.RawArgs != nil && len(modprobe.RawArgs.Unload) > 0

	if moduleNameDefined {
		if rawLoadArgsDefined || rawUnloadArgsDefined {
			return errors.New("rawArgs cannot be set when moduleName is set")
		}
	} else if !rawLoadArgsDefined || !rawUnloadArgsDefined {
		return errors.New("load and unload rawArgs must be set when moduleName is unset")
	}

	if modprobe.ModulesLoadingOrder != nil {
		if len(modprobe.ModulesLoadingOrder) < 2 {
			return errors.New("if a loading order is defined, at least two values must be defined")
		}

		if !moduleNameDefined {
			return errors.New("if a loading order is defined, moduleName must be set")
		}

		if modprobe.ModulesLoadingOrder[0] != moduleName {
			return errors.New("if a loading order is defined, the first element must be moduleName")
		}

		s := sets.New[string]()

		for _, modName := range modprobe.ModulesLoadingOrder {
			if s.Has(modName) {
				return fmt.Errorf("%q: duplicate value in the loading order list", modName)
			}

			s.Insert(modName)
		}
	}

	if modprobe.ModprobedDir != "" {
		if !isWellFormedAbsolutePath(modprobe.ModprobedDir) {
			return fmt.Errorf("modprobedDir %q must be a well-formed absolute path", modprobe.ModprobedDir)
		}
	}

	return nil
}

func isWellFormedAbsolutePath(p string) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	trimmed := strings.TrimSuffix(p, "/")
	if trimmed == "" {
		trimmed = "/"
	}
	return filepath.Clean(trimmed) == trimmed
}

func validateSignSection(sign *kmmv1beta1.Sign, dirName string) error {
	if sign == nil {
		return nil
	}
	if len(sign.FilesToSign) == 0 {
		return fmt.Errorf("filesToSign is required when Sign is set")
	}
	for _, filePath := range sign.FilesToSign {
		if !strings.HasPrefix(filepath.Clean(filePath), dirName+"/") {
			return fmt.Errorf("filesToSign[%q] must be under dirName %q", filePath, dirName)
		}
	}
	return nil
}

func validateFilesToSign(container kmmv1beta1.ModuleLoaderContainerSpec) error {
	dirName := container.Modprobe.DirName

	// Validate global Sign section
	if err := validateSignSection(container.Sign, dirName); err != nil {
		return fmt.Errorf("global Sign: %v", err)
	}

	// Validate Sign section in each kernelMapping
	for idx, km := range container.KernelMappings {
		if err := validateSignSection(km.Sign, dirName); err != nil {
			return fmt.Errorf("kernelMappings[%d].Sign: %v", idx, err)
		}
	}

	return nil
}

func validateTolerations(tolerations []corev1.Toleration) error {

	for i, toleration := range tolerations {
		tolIndex := fmt.Sprintf("Toleration[%d]", i)

		if len(toleration.Key) > 0 {
			if errs := validation.IsQualifiedName(toleration.Key); len(errs) > 0 {
				return fmt.Errorf("%s invalid key '%s': %s", tolIndex, toleration.Key, strings.Join(errs, "; "))
			}
		}

		if len(toleration.Key) == 0 && toleration.Operator != corev1.TolerationOpExists {
			return fmt.Errorf("%s operator must be 'Exists' when key is empty", tolIndex)
		}

		if toleration.TolerationSeconds != nil && toleration.Effect != corev1.TaintEffectNoExecute {
			return fmt.Errorf("%s effect must be 'NoExecute' when tolerationSeconds is set", tolIndex)
		}

		switch toleration.Operator {
		case corev1.TolerationOpEqual, "":
			if errs := validation.IsValidLabelValue(toleration.Value); len(errs) > 0 {
				return fmt.Errorf("%s invalid value '%s' for Equal operator %s", tolIndex, toleration.Value, strings.Join(errs, "; "))
			}
		case corev1.TolerationOpExists:
			if len(toleration.Value) > 0 {
				return fmt.Errorf("%s value must be empty when operator is 'Exists'", tolIndex)
			}
		default:
			return fmt.Errorf("%s invalid operator '%s', allowed values are ['Equal', 'Exists']", tolIndex, toleration.Operator)
		}

		if len(toleration.Effect) > 0 {
			validEffects := []corev1.TaintEffect{corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute}
			valid := false
			for _, v := range validEffects {
				if toleration.Effect == v {
					valid = true
					break
				}
			}
			if !valid {
				return fmt.Errorf("%s invalid effect '%s', allowed values are ['NoSchedule', 'PreferNoSchedule', 'NoExecute']", tolIndex, toleration.Effect)
			}
		}
	}
	return nil
}
