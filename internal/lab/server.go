// Package lab runs a migration on a scratch server and watches what other sessions notice of it.
package lab

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/umpty/lockcost/internal/sqltext"
)

// What a scratch server can be refused for.
var (
	ErrServer   = errors.New("the server is written as an image such as mysql:8.4.13, or as mysql://user@host:port")
	ErrPassword = errors.New("a password in an option can be read by others on this machine: put it in LOCKCOST_PASSWORD")
	ErrDocker   = errors.New("docker is needed to start a scratch server, or name one that runs with --server mysql://user@host:port")
	ErrNotEmpty = errors.New("this server holds other databases, and a scratch server has to be empty")
	ErrOld      = errors.New("this version is not supported: MySQL from 5.7 and MariaDB from 10.5 are")
	ErrWatch    = errors.New("the locks cannot be watched: start MariaDB with --performance-schema=ON")
	ErrStart    = errors.New("the scratch server did not start")
)

const (
	label        = "org.umpty.lockcost"
	lifetime     = "7200"
	startLimit   = 5 * time.Minute
	retryEvery   = 250 * time.Millisecond
	stopLimit    = 30 * time.Second
	passwordSize = 24
	logLines     = "5"
	versionParts = 3
	versionStep  = 100
	system       = "mysql"
	setting      = "--env"
	helperSchema = "lockcost"

	oldestMySQL   = 50700
	oldestMariaDB = 100500
)

// Options say which server to use and how it has to be set up.
type Options struct {
	// Server is an image name or a mysql:// address.
	Server   string
	Password string
	// Settings are started with a server that lockcost starts itself, in the spelling of the server.
	Settings map[string]string
	// Progress gets a line for what takes long.
	Progress func(string)
}

// Server is a scratch server that is in use.
type Server struct {
	pool      *sql.DB
	container string
	created   []string
	// Name is the image or the address without the user.
	Name string
	// Version is what the server says about itself.
	Version string
	Dialect sqltext.Dialect
	// Own says that lockcost started the server and may change its settings.
	Own bool
}

// Open connects to a scratch server, and starts it first when it is an image.
func Open(ctx context.Context, options Options) (*Server, error) {
	address, isAddress, err := parse(options.Server)
	if err != nil {
		return nil, err
	}

	server := &Server{Name: options.Server}
	if isAddress {
		server.Name = address.Host
		if options.Password != "" {
			address.User = url.UserPassword(address.User.Username(), options.Password)
		}
	} else if address, err = server.start(ctx, options); err != nil {
		return nil, errors.Join(err, server.stop(ctx))
	}

	if err := server.connect(ctx, address); err != nil {
		return nil, errors.Join(err, server.stop(ctx))
	}

	if err := server.accept(ctx); err != nil {
		return nil, errors.Join(err, server.stop(ctx))
	}

	return server, nil
}

func parse(server string) (address *url.URL, isAddress bool, err error) {
	if regexp.MustCompile(`^[a-z0-9][a-zA-Z0-9._/:@-]*:[a-zA-Z0-9._-]+$`).MatchString(server) && !strings.Contains(server, "://") {
		return nil, false, nil
	}

	address, err = url.Parse(server)
	if err != nil || address.Scheme != system && address.Scheme != "mysqls" || address.Hostname() == "" || address.User.Username() == "" {
		return nil, false, ErrServer
	}

	if _, has := address.User.Password(); has {
		return nil, false, ErrPassword
	}

	if address.Port() == "" {
		address.Host += ":3306"
	}

	return address, true, nil
}

// start runs a container that ends by itself, also when nobody is left to stop it.
func (s *Server) start(ctx context.Context, options Options) (*url.URL, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, ErrDocker
	}

	if err := sweep(ctx); err != nil {
		return nil, err
	}

	if err := fetch(ctx, options); err != nil {
		return nil, err
	}

	options.Progress("starting " + options.Server + " in Docker")

	password := rand.Text()[:passwordSize]
	s.container, s.Own = "lockcost-"+strings.ToLower(rand.Text()), true

	arguments := []string{
		"run", "--detach", "--pull", "never", "--name", s.container, "--label", label, "--publish", "127.0.0.1::3306", "--cpus", "2", "--memory", "1g",
		setting, "MYSQL_ROOT_PASSWORD", setting, "MARIADB_ROOT_PASSWORD", setting, "MYSQL_ROOT_HOST", "--entrypoint", "sh", options.Server, "-c",
		`exec timeout ` + lifetime + ` "$(command -v docker-entrypoint.sh || echo /docker-entrypoint.sh)" "$@"`, "sh",
		"--performance-schema=ON", "--loose-innodb-buffer-pool-chunk-size=1M", "--skip-log-bin",
	}

	for _, name := range slices.Sorted(keys(options.Settings)) {
		arguments = append(arguments, "--loose-"+strings.ReplaceAll(name, "_", "-")+"="+options.Settings[name])
	}

	// Docker makes the container also when its client is stopped halfway, so this is not stopped with the rest.
	starting, cancel := context.WithTimeout(context.WithoutCancel(ctx), startLimit)
	defer cancel()

	run := docker(starting, arguments...)
	run.SysProcAttr = ownGroup()
	run.Env = append(os.Environ(), "MYSQL_ROOT_PASSWORD="+password, "MARIADB_ROOT_PASSWORD="+password, "MYSQL_ROOT_HOST=%")

	if _, err := output(run); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStart, err)
	}

	host, err := s.published(ctx)
	if err != nil {
		return nil, err
	}

	return &url.URL{Scheme: system, User: url.UserPassword("root", password), Host: host}, nil
}

// published returns the address of the container. A busy Docker says nothing for a while, and without an address
// the driver would go to the usual port, where a server of somebody else can be.
func (s *Server) published(ctx context.Context) (string, error) {
	for started := time.Now(); ; time.Sleep(retryEvery) {
		ports, err := output(docker(ctx, "port", s.container, "3306/tcp"))
		first, _, _ := strings.Cut(ports, "\n")

		if _, port, malformed := net.SplitHostPort(first); err == nil && malformed == nil && port != "" {
			return first, nil
		}

		if ctx.Err() != nil {
			return "", fmt.Errorf("%w: %w", ErrStart, ctx.Err())
		}

		if !s.runs(ctx) || time.Since(started) > startLimit {
			return "", s.died(ctx)
		}
	}
}

func (s *Server) runs(ctx context.Context) bool {
	running, err := output(docker(ctx, "inspect", "--format", "{{.State.Running}}", s.container))

	return err == nil && running == "true"
}

// fetch gets the image when it is not there yet.
func fetch(ctx context.Context, options Options) error {
	if _, err := output(docker(ctx, "image", "inspect", options.Server)); err == nil {
		return nil
	}

	options.Progress("fetching " + options.Server)

	if _, err := output(docker(ctx, "pull", "--quiet", options.Server)); err != nil {
		return fmt.Errorf("%w: %w", ErrStart, err)
	}

	return nil
}

// sweep removes what a run left behind that was killed. Its container ended by itself.
func sweep(ctx context.Context) error {
	left, err := output(docker(ctx, "ps", "--all", "--quiet", "--filter", "label="+label, "--filter", "status=exited"))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStart, err)
	}

	for container := range strings.FieldsSeq(left) {
		_, _ = output(docker(ctx, "rm", "--volumes", container)) //nolint:errcheck // another run may have removed it first
	}

	return nil
}

func keys(settings map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for name := range settings {
			if !yield(name) {
				return
			}
		}
	}
}

func docker(ctx context.Context, arguments ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", arguments...) //nolint:gosec // nothing in the arguments is read by a shell or as an option
}

func output(command *exec.Cmd) (string, error) {
	var problem strings.Builder

	command.Stderr = &problem

	out, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, complaint(problem.String()))
	}

	return strings.TrimSpace(string(out)), nil
}

// complaint returns the last line of docker that is not its advice.
func complaint(said string) string {
	last := ""

	for line := range strings.Lines(said) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "Run 'docker") {
			last = line
		}
	}

	return last
}

// died tells why the server in a container does not answer.
func (s *Server) died(ctx context.Context) error {
	logs, err := docker(ctx, "logs", "--tail", logLines, s.container).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w, and its log cannot be read: %w", ErrStart, err)
	}

	return fmt.Errorf("%w: %s", ErrStart, strings.TrimSpace(string(logs)))
}

func (s *Server) connect(ctx context.Context, address *url.URL) error {
	config := mysql.NewConfig()
	config.Net, config.Addr = "tcp", address.Host
	config.User = address.User.Username()
	config.Passwd, _ = address.User.Password()
	config.InterpolateParams = true
	config.Logger = log.New(io.Discard, "", 0)

	if address.Scheme == "mysqls" {
		config.TLSConfig = "true"
	}

	connector, err := mysql.NewConnector(config)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}

	s.pool = sql.OpenDB(connector)

	return s.answers(ctx)
}

// answers waits until the server does, as long as its container runs.
func (s *Server) answers(ctx context.Context) error {
	for started := time.Now(); ; time.Sleep(retryEvery) {
		err := s.pool.PingContext(ctx)
		if err == nil {
			return nil
		}

		if ctx.Err() != nil || !s.Own {
			return fmt.Errorf("connect to %s: %w", s.Name, err)
		}

		if !s.runs(ctx) {
			return s.died(ctx)
		}

		if time.Since(started) > startLimit {
			return fmt.Errorf("%w: %w", s.died(ctx), err)
		}
	}
}

// accept reads what the server is and refuses one that is in use or that cannot tell what is asked.
func (s *Server) accept(ctx context.Context) error {
	if err := s.pool.QueryRowContext(ctx, "SELECT VERSION()").Scan(&s.Version); err != nil {
		return fmt.Errorf("read the version: %w", err)
	}

	s.Dialect = DialectOf(s.Version)
	if s.Dialect.MariaDB && s.Dialect.Version < oldestMariaDB || s.Dialect.Version < oldestMySQL {
		return fmt.Errorf("%s: %w", s.Version, ErrOld)
	}

	others, err := s.strings(ctx, `SELECT schema_name FROM information_schema.schemata
		WHERE schema_name NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys') ORDER BY schema_name`)
	if err != nil {
		return err
	}

	if len(others) > 0 {
		return fmt.Errorf("%w: %s", ErrNotEmpty, strings.Join(others, ", "))
	}

	var watched bool
	if err := s.pool.QueryRowContext(ctx, "SELECT @@performance_schema").Scan(&watched); err != nil || !watched {
		return ErrWatch
	}

	const watch = "UPDATE performance_schema.setup_instruments SET enabled = 'YES' WHERE name = 'wait/lock/metadata/sql/mdl'"
	if _, err := s.pool.ExecContext(ctx, watch); err != nil {
		return fmt.Errorf("watch the locks: %w", err)
	}

	return s.create(ctx, helperSchema)
}

// DialectOf reads the version that a server reports.
func DialectOf(version string) sqltext.Dialect {
	dialect := sqltext.Dialect{MariaDB: strings.Contains(strings.ToLower(version), "mariadb")}
	version = strings.TrimPrefix(version, "5.5.5-")

	for _, part := range regexp.MustCompile(`\d+`).FindAllString(version, versionParts) {
		number, _ := strconv.Atoi(part) //nolint:errcheck // the pattern takes digits only
		dialect.Version = dialect.Version*versionStep + number
	}

	return dialect
}

// create makes a database and remembers to remove it. It fails when it exists.
func (s *Server) create(ctx context.Context, schema string) error {
	if _, err := s.pool.ExecContext(ctx, "CREATE DATABASE "+sqltext.Quote(schema)); err != nil {
		return fmt.Errorf("create the database %s: %w", schema, err)
	}

	s.created = append(s.created, schema)

	return nil
}

func (s *Server) strings(ctx context.Context, query string, arguments ...any) ([]string, error) {
	rows, err := s.pool.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("ask the scratch server: %w", err)
	}

	defer rows.Close() //nolint:errcheck // rows.Err tells what matters

	var found []string

	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, fmt.Errorf("ask the scratch server: %w", err)
		}

		found = append(found, value)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ask the scratch server: %w", err)
	}

	return found, nil
}

// Close removes everything that was made: the container, or the databases on a server of somebody else.
func (s *Server) Close(ctx context.Context) error {
	return s.stop(ctx)
}

func (s *Server) stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopLimit)
	defer cancel()

	if s.container != "" {
		if s.pool != nil {
			_ = s.pool.Close() //nolint:errcheck // the server goes away in the next line
		}

		if _, err := output(docker(ctx, "rm", "--force", "--volumes", s.container)); err != nil {
			return fmt.Errorf("remove the container %s: %w", s.container, err)
		}

		return nil
	}

	if s.pool == nil {
		return nil
	}

	var problems []error

	for _, schema := range s.created {
		if sqltext.System(schema) {
			continue
		}

		if _, err := s.pool.ExecContext(ctx, "DROP DATABASE IF EXISTS "+sqltext.Quote(schema)); err != nil {
			problems = append(problems, fmt.Errorf("remove the database %s: %w", schema, err))
		}
	}

	return errors.Join(append(problems, s.pool.Close())...)
}
