package deploygen

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
)

type composeProject struct {
	Name     string                    `yaml:"name"`
	Services map[string]composeService `yaml:"services"`
	Volumes  map[string]struct{}       `yaml:"volumes,omitempty"`
}

type composeService struct {
	Image       string                       `yaml:"image"`
	Restart     string                       `yaml:"restart"`
	Command     []string                     `yaml:"command,omitempty"`
	Ports       []string                     `yaml:"ports,omitempty"`
	Environment map[string]string            `yaml:"environment"`
	Volumes     []string                     `yaml:"volumes,omitempty"`
	ReadOnly    bool                         `yaml:"read_only,omitempty"`
	Tmpfs       []string                     `yaml:"tmpfs,omitempty"`
	CapDrop     []string                     `yaml:"cap_drop,omitempty"`
	SecurityOpt []string                     `yaml:"security_opt,omitempty"`
	StopGrace   string                       `yaml:"stop_grace_period,omitempty"`
	DependsOn   map[string]composeDependency `yaml:"depends_on,omitempty"`
	Healthcheck *composeHealthcheck          `yaml:"healthcheck,omitempty"`
	Deploy      *composeDeploy               `yaml:"deploy,omitempty"`
}

type composeDependency struct {
	Condition string `yaml:"condition"`
}

type composeHealthcheck struct {
	Test     []string `yaml:"test"`
	Interval string   `yaml:"interval"`
	Timeout  string   `yaml:"timeout"`
	Retries  int      `yaml:"retries"`
}

type composeDeploy struct {
	Replicas int `yaml:"replicas"`
}

const composePostgresVolume = "postgres-data"

// composeFiles lists every file renderCompose writes.
var composeFiles = []string{".env.example", "config.snapshot.json", "docker-compose.yml"}

// OperatorEnvFile is the operator's Compose interpolation file. Publication
// carries an existing one into each regenerated directory; Scenery never
// reads it.
const OperatorEnvFile = ".env"

// renderCompose writes docker-compose.yml, config.snapshot.json and
// .env.example. Compose reads .env for `${NAME}` interpolation; every
// required variable fails `docker compose up` with a message when unset.
func renderCompose(plan Plan) ([]File, error) {
	project := composeProject{Name: plan.App, Services: map[string]composeService{}}
	env := composeEnvironment(plan)
	for _, role := range plan.Roles() {
		serviceEnv := map[string]string{"SCENERY_CONFIG_FILE": ConfigPath, "SCENERY_ROLE": role}
		if plan.Database != "" {
			serviceEnv["SCENERY_REPLICA_COUNT"] = strconv.Itoa(plan.ReplicaCount())
		}
		service := composeService{
			Image:       plan.Image,
			Restart:     "unless-stopped",
			Environment: serviceEnv,
			Volumes:     []string{"./config.snapshot.json:" + ConfigPath + ":ro"},
			ReadOnly:    true,
			Tmpfs:       []string{"/tmp"},
			CapDrop:     []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges:true"},
			StopGrace:   "30s",
		}
		for name, value := range env {
			service.Environment[name] = value
		}
		if role != RoleWorker {
			service.Ports = []string{fmt.Sprintf("%d:%d", Port, Port)}
		} else if replicas := plan.RoleReplicas(role); replicas > 1 {
			service.Deploy = &composeDeploy{Replicas: replicas}
		}
		if plan.Database != "" {
			service.DependsOn = map[string]composeDependency{plan.DatabaseService(): {Condition: "service_healthy"}}
		}
		project.Services[plan.WorkloadName(role)] = service
	}
	if plan.Database != "" {
		postgres := composeService{
			Image:   plan.PostgresImage,
			Restart: "unless-stopped",
			Environment: map[string]string{
				"POSTGRES_USER":     databaseUser,
				"POSTGRES_DB":       plan.Database,
				"POSTGRES_PASSWORD": required("POSTGRES_PASSWORD"),
			},
			Volumes: []string{composePostgresVolume + ":/var/lib/postgresql"},
			Healthcheck: &composeHealthcheck{
				Test:     []string{"CMD", "pg_isready", "-U", databaseUser, "-d", plan.Database},
				Interval: "5s", Timeout: "5s", Retries: 12,
			},
		}
		if plan.DatabaseMaxConnections > 0 {
			postgres.Command = []string{"postgres", "-c", "max_connections=" + strconv.Itoa(plan.DatabaseMaxConnections)}
		}
		project.Services[plan.DatabaseService()] = postgres
		project.Volumes = map[string]struct{}{composePostgresVolume: {}}
	}
	rolesLine := "Roles: " + strings.Join(plan.Roles(), ", ")
	if plan.Database != "" {
		rolesLine += "; SCENERY_REPLICA_COUNT " + strconv.Itoa(plan.ReplicaCount())
	}
	compose, err := yamlFile(plan.entryHeader(
		"Start it with: cp .env.example .env && docker compose up -d",
		rolesLine,
	), project)
	if err != nil {
		return nil, err
	}
	snapshot, err := plan.SnapshotJSON()
	if err != nil {
		return nil, err
	}
	return []File{
		{Path: ".env.example", Data: envExample(plan, composeEnvVars(plan))},
		{Path: "config.snapshot.json", Data: snapshot},
		{Path: "docker-compose.yml", Data: compose},
	}, nil
}

// composeEnvironment maps every runtime variable to its interpolation. The
// bundled database's URL is composed from POSTGRES_PASSWORD.
func composeEnvironment(plan Plan) map[string]string {
	env := map[string]string{}
	for _, variable := range plan.RuntimeEnv() {
		switch {
		case variable.Name == "DATABASE_URL":
			env[variable.Name] = fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", databaseUser, required("POSTGRES_PASSWORD"), net.JoinHostPort(plan.DatabaseService(), "5432"), plan.Database)
		case variable.Optional:
			env[variable.Name] = "${" + variable.Name + ":-}"
		default:
			env[variable.Name] = required(variable.Name)
		}
	}
	return env
}

// composeEnvVars lists the .env variables: the bundled database takes a
// password instead of a URL.
func composeEnvVars(plan Plan) []EnvVar {
	var out []EnvVar
	for _, variable := range plan.RuntimeEnv() {
		if variable.Name == "DATABASE_URL" {
			variable = EnvVar{Name: "POSTGRES_PASSWORD", Secret: true, Comment: "password of the bundled PostgreSQL database (URL-safe characters only)"}
		}
		out = append(out, variable)
	}
	slices.SortFunc(out, func(a, b EnvVar) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func required(name string) string {
	return "${" + name + ":?set " + name + " in .env}"
}
