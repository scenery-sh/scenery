package deploygen

import (
	"slices"
	"strconv"
	"strings"
)

type k8sMeta struct {
	Name        string            `yaml:"name,omitempty"`
	Namespace   string            `yaml:"namespace,omitempty"`
	Labels      map[string]string `yaml:"labels,omitempty"`
	Annotations map[string]string `yaml:"annotations,omitempty"`
}

type k8sObject struct {
	APIVersion string            `yaml:"apiVersion"`
	Kind       string            `yaml:"kind"`
	Metadata   k8sMeta           `yaml:"metadata"`
	Type       string            `yaml:"type,omitempty"`
	Data       map[string]string `yaml:"data,omitempty"`
	StringData map[string]string `yaml:"stringData,omitempty"`
	Spec       any               `yaml:"spec,omitempty"`
}

type kustomization struct {
	APIVersion string   `yaml:"apiVersion"`
	Kind       string   `yaml:"kind"`
	Namespace  string   `yaml:"namespace,omitempty"`
	Resources  []string `yaml:"resources"`
}

type deploymentSpec struct {
	Replicas int             `yaml:"replicas"`
	Selector labelSelector   `yaml:"selector"`
	Template podTemplateSpec `yaml:"template"`
}

type labelSelector struct {
	MatchLabels map[string]string `yaml:"matchLabels"`
}

type podTemplateSpec struct {
	Metadata k8sMeta `yaml:"metadata"`
	Spec     podSpec `yaml:"spec"`
}

type podSpec struct {
	AutomountServiceAccountToken  bool               `yaml:"automountServiceAccountToken"`
	TerminationGracePeriodSeconds int                `yaml:"terminationGracePeriodSeconds"`
	SecurityContext               podSecurityContext `yaml:"securityContext"`
	Containers                    []container        `yaml:"containers"`
	Volumes                       []volume           `yaml:"volumes"`
}

type podSecurityContext struct {
	RunAsNonRoot   bool           `yaml:"runAsNonRoot"`
	RunAsUser      int            `yaml:"runAsUser"`
	RunAsGroup     int            `yaml:"runAsGroup"`
	SeccompProfile seccompProfile `yaml:"seccompProfile"`
}

type seccompProfile struct {
	Type string `yaml:"type"`
}

type container struct {
	Name            string                   `yaml:"name"`
	Image           string                   `yaml:"image"`
	Ports           []containerPort          `yaml:"ports"`
	Env             []envVar                 `yaml:"env"`
	EnvFrom         []envFromSource          `yaml:"envFrom,omitempty"`
	StartupProbe    probe                    `yaml:"startupProbe"`
	LivenessProbe   probe                    `yaml:"livenessProbe"`
	ReadinessProbe  probe                    `yaml:"readinessProbe"`
	SecurityContext containerSecurityContext `yaml:"securityContext"`
	VolumeMounts    []volumeMount            `yaml:"volumeMounts"`
}

type containerPort struct {
	Name          string `yaml:"name"`
	ContainerPort int    `yaml:"containerPort"`
	Protocol      string `yaml:"protocol"`
}

type envVar struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

type envFromSource struct {
	SecretRef secretRef `yaml:"secretRef"`
}

type secretRef struct {
	Name     string `yaml:"name"`
	Optional bool   `yaml:"optional"`
}

type probe struct {
	HTTPGet          httpGet `yaml:"httpGet"`
	PeriodSeconds    int     `yaml:"periodSeconds"`
	FailureThreshold int     `yaml:"failureThreshold"`
}

type httpGet struct {
	Path string `yaml:"path"`
	Port string `yaml:"port"`
}

type containerSecurityContext struct {
	RunAsNonRoot             bool         `yaml:"runAsNonRoot"`
	RunAsUser                int          `yaml:"runAsUser"`
	RunAsGroup               int          `yaml:"runAsGroup"`
	ReadOnlyRootFilesystem   bool         `yaml:"readOnlyRootFilesystem"`
	AllowPrivilegeEscalation bool         `yaml:"allowPrivilegeEscalation"`
	Capabilities             capabilities `yaml:"capabilities"`
}

type capabilities struct {
	Drop []string `yaml:"drop"`
}

type volumeMount struct {
	Name      string `yaml:"name"`
	MountPath string `yaml:"mountPath"`
	ReadOnly  bool   `yaml:"readOnly,omitempty"`
}

type volume struct {
	Name      string           `yaml:"name"`
	ConfigMap *configMapSource `yaml:"configMap,omitempty"`
	EmptyDir  *struct{}        `yaml:"emptyDir,omitempty"`
}

type configMapSource struct {
	Name string `yaml:"name"`
}

type serviceSpec struct {
	Type     string            `yaml:"type"`
	Selector map[string]string `yaml:"selector"`
	Ports    []servicePort     `yaml:"ports"`
}

type servicePort struct {
	Name       string `yaml:"name"`
	Port       int    `yaml:"port"`
	TargetPort string `yaml:"targetPort"`
	Protocol   string `yaml:"protocol"`
}

// renderK8s writes a kustomization of the ConfigMap, one Deployment per role
// and the ingress Service, plus secret.example.yaml. The Secret template is
// deliberately not a kustomization resource: `kubectl apply -k` would
// otherwise overwrite live credentials with empty placeholders.
func renderK8s(plan Plan) ([]File, error) {
	snapshot, err := plan.SnapshotJSON()
	if err != nil {
		return nil, err
	}
	configMap, err := yamlFile(plan.header(), k8sObject{APIVersion: "v1", Kind: "ConfigMap",
		Metadata: k8sMeta{Name: plan.ConfigMapName(), Labels: plan.labels("")},
		Data:     map[string]string{"config.json": string(snapshot)}})
	if err != nil {
		return nil, err
	}
	files := []File{{Path: "configmap.yaml", Data: configMap}}
	resources := []string{"configmap.yaml"}
	secretKeys := plan.RuntimeEnv()
	// The Secret is optional only when every key is (telemetry alone).
	secretOptional := true
	for _, variable := range secretKeys {
		secretOptional = secretOptional && variable.Optional
	}
	for _, role := range plan.Roles() {
		path := "deployment.yaml"
		if role != RoleAll {
			path = "deployment-" + role + ".yaml"
		}
		roleHeader := "Role: " + role
		if plan.Database != "" {
			roleHeader += "; SCENERY_REPLICA_COUNT " + strconv.Itoa(plan.ReplicaCount()) + " counts every pod sharing the database budget"
		}
		data, err := yamlFile(plan.header(roleHeader),
			plan.deployment(role, secretOptional))
		if err != nil {
			return nil, err
		}
		files = append(files, File{Path: path, Data: data})
		resources = append(resources, path)
	}
	ingress := RoleAll
	if plan.SplitRoles {
		ingress = RoleIngress
	}
	service, err := yamlFile(plan.header(), k8sObject{APIVersion: "v1", Kind: "Service",
		Metadata: k8sMeta{Name: plan.App, Labels: plan.labels("")},
		Spec: serviceSpec{Type: "ClusterIP", Selector: plan.labels(ingress),
			Ports: []servicePort{{Name: "http", Port: 80, TargetPort: "http", Protocol: "TCP"}}}})
	if err != nil {
		return nil, err
	}
	files = append(files, File{Path: "service.yaml", Data: service})
	resources = append(resources, "service.yaml")
	stringData := map[string]string{}
	var comments []string
	for _, variable := range secretKeys {
		stringData[variable.Name] = ""
		kind := "required"
		if variable.Optional {
			kind = "optional"
		}
		comments = append(comments, variable.Name+": "+kind+", "+variable.Comment)
	}
	namespaceFlag := ""
	if plan.Namespace != "" {
		namespaceFlag = " -n " + plan.Namespace
	}
	secret, err := yamlFile(append([]string{
		strings.TrimPrefix(Marker(plan.Format), "# ") + " Template only; never commit real secrets.",
		"Not listed in kustomization.yaml, so `kubectl apply -k` never overwrites live credentials.",
		"Fill a copy outside version control and apply it once with `kubectl apply" + namespaceFlag + " -f <file>`,",
		"or create it with `kubectl create secret generic " + plan.SecretName() + namespaceFlag + " --from-env-file=<file>`.",
		"",
	}, comments...), k8sObject{APIVersion: "v1", Kind: "Secret",
		Metadata: k8sMeta{Name: plan.SecretName(), Namespace: plan.Namespace, Labels: plan.labels("")}, Type: "Opaque", StringData: stringData})
	if err != nil {
		return nil, err
	}
	files = append(files, File{Path: "secret.example.yaml", Data: secret})
	kustomize, err := yamlFile(plan.entryHeader("Apply with: kubectl apply"+namespaceFlag+" -k <dir>, after creating Secret "+plan.SecretName()+" from secret.example.yaml."),
		kustomization{APIVersion: "kustomize.config.k8s.io/v1beta1", Kind: "Kustomization", Namespace: plan.Namespace, Resources: resources})
	if err != nil {
		return nil, err
	}
	files = append(files, File{Path: "kustomization.yaml", Data: kustomize})
	sortFiles(files)
	return files, nil
}

// labels selects the application, and with a role one Deployment's pods.
func (plan Plan) labels(role string) map[string]string {
	labels := map[string]string{"app.kubernetes.io/name": plan.App, "app.kubernetes.io/managed-by": "scenery"}
	if role != "" {
		labels["app.kubernetes.io/component"] = role
	}
	return labels
}

// deployment is one role's Deployment. Every role serves /healthz and
// /readyz on its listener (scenery-kernel answers probes before its role
// check), so worker pods are probed too; only ingress pods back the Service.
func (plan Plan) deployment(role string, secretOptional bool) k8sObject {
	selector := map[string]string{"app.kubernetes.io/name": plan.App, "app.kubernetes.io/component": role}
	containerEnv := []envVar{
		{Name: "SCENERY_CONFIG_FILE", Value: ConfigPath},
		{Name: "SCENERY_ROLE", Value: role},
	}
	if plan.Database != "" {
		containerEnv = append(containerEnv, envVar{Name: "SCENERY_REPLICA_COUNT", Value: strconv.Itoa(plan.ReplicaCount())})
	}
	main := container{
		Name:  "kernel",
		Image: plan.Image,
		Ports: []containerPort{{Name: "http", ContainerPort: Port, Protocol: "TCP"}},
		Env:   containerEnv,
		// The startup window covers schema preparation and worker startup
		// before liveness takes over.
		StartupProbe:   probe{HTTPGet: httpGet{Path: "/healthz", Port: "http"}, PeriodSeconds: 2, FailureThreshold: 30},
		LivenessProbe:  probe{HTTPGet: httpGet{Path: "/healthz", Port: "http"}, PeriodSeconds: 10, FailureThreshold: 3},
		ReadinessProbe: probe{HTTPGet: httpGet{Path: "/readyz", Port: "http"}, PeriodSeconds: 5, FailureThreshold: 3},
		SecurityContext: containerSecurityContext{RunAsNonRoot: true, RunAsUser: nonrootID, RunAsGroup: nonrootID,
			ReadOnlyRootFilesystem: true, Capabilities: capabilities{Drop: []string{"ALL"}}},
		EnvFrom: []envFromSource{{SecretRef: secretRef{Name: plan.SecretName(), Optional: secretOptional}}},
		VolumeMounts: []volumeMount{
			{Name: "config", MountPath: "/etc/scenery", ReadOnly: true},
			{Name: "tmp", MountPath: "/tmp"},
		},
	}
	return k8sObject{APIVersion: "apps/v1", Kind: "Deployment",
		Metadata: k8sMeta{Name: plan.WorkloadName(role), Labels: plan.labels(role)},
		Spec: deploymentSpec{
			Replicas: plan.RoleReplicas(role),
			Selector: labelSelector{MatchLabels: selector},
			Template: podTemplateSpec{
				// The revision hashes the snapshot, so a configuration change rolls the pods.
				Metadata: k8sMeta{Labels: plan.labels(role), Annotations: map[string]string{"scenery.sh/config-revision": plan.Snapshot.Revision}},
				Spec: podSpec{
					TerminationGracePeriodSeconds: 30,
					SecurityContext:               podSecurityContext{RunAsNonRoot: true, RunAsUser: nonrootID, RunAsGroup: nonrootID, SeccompProfile: seccompProfile{Type: "RuntimeDefault"}},
					Containers:                    []container{main},
					Volumes: []volume{
						{Name: "config", ConfigMap: &configMapSource{Name: plan.ConfigMapName()}},
						{Name: "tmp", EmptyDir: &struct{}{}},
					},
				},
			},
		}}
}

func sortFiles(files []File) {
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
}
