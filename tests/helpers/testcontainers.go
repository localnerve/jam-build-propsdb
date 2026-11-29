// testcontainers.go
//
// A scalable, high performance drop-in replacement for the jam-build nodejs data service
// Copyright (c) 2026 Alex Grant <info@localnerve.com> (https://www.localnerve.com), LocalNerve LLC
//
// This file is part of jam-build-propsdb.
// jam-build-propsdb is free software: you can redistribute it and/or modify it
// under the terms of the GNU Affero General Public License as published by the Free Software
// Foundation, either version 3 of the License, or (at your option) any later version.
// jam-build-propsdb is distributed in the hope that it will be useful, but WITHOUT ANY WARRANTY;
// without even the implied warranty of MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.
// See the GNU Affero General Public License for more details.
// You should have received a copy of the GNU Affero General Public License along with jam-build-propsdb.
// If not, see <https://www.gnu.org/licenses/>.
// Additional terms under GNU AGPL version 3 section 7:
// a) The reasonable legal notice of original copyright and author attribution must be preserved
//    by including the string: "Copyright (c) 2026 Alex Grant <info@localnerve.com> (https://www.localnerve.com), LocalNerve LLC"
//    in this material, copies, or source code of derived works.

// This file is a helper for running tests with testcontainers.
// It is used by the e2e tests in tests/e2e-js in a standalone executable and by other test files in the test helpers package.
// Expects environment variables to be loaded from .env files.
//

package helpers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"archive/tar"
	"io"
	"path/filepath"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	_ "github.com/go-sql-driver/mysql"
	"github.com/localnerve/jam-build-propsdb/data"
	"github.com/moby/moby/api/types/container"
	mobyNet "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

type TestContainers struct {
	Network             *testcontainers.DockerNetwork
	DBContainer         testcontainers.Container
	AuthorizerContainer testcontainers.Container
	PropsDBContainer    testcontainers.Container
	CoverageDir         string
}

func (tc *TestContainers) Terminate(t *testing.T) {
	ctx := context.Background()
	if tc.PropsDBContainer != nil {
		if tc.CoverageDir != "" {
			// We MUST trigger the Go coverage flush by sending SIGTERM.
			// The app now sleeps for 5 seconds AFTER flushing to allow us to extract files.
			logMessage(t, "Signaling PropsDB container %s to flush coverage data...", tc.PropsDBContainer.GetContainerID())

			// Use the docker client directly since the testcontainers-go Container interface
			// might not expose Signal() in the current version.
			cli, err := client.New(client.FromEnv)
			if err == nil {
				options := client.ContainerKillOptions{
					Signal: "SIGTERM",
				}
				if _, killErr := cli.ContainerKill(ctx, tc.PropsDBContainer.GetContainerID(), options); killErr != nil {
					logMessage(t, "Warning: Failed to signal PropsDB container via Docker API: %v", killErr)
				}
				if err := cli.Close(); err != nil {
					logMessage(t, "Warning: Failed to close Docker client after signaling: %v", err)
				}
			} else {
				logMessage(t, "Warning: Failed to create Docker client for signaling: %v", err)
			}

			// Give the app a moment to write the files (it sleeps for 5s, so 2s is safe)
			time.Sleep(2 * time.Second)

			tc.collectCoverage(t)
		}
		if err := tc.PropsDBContainer.Terminate(ctx); err != nil {
			logMessage(t, "Failed to terminate PropsDB: %v", err)
		}
	}
	if tc.AuthorizerContainer != nil {
		if err := tc.AuthorizerContainer.Terminate(ctx); err != nil {
			logMessage(t, "Failed to terminate Authorizer: %v", err)
		}
	}
	if tc.DBContainer != nil {
		if err := tc.DBContainer.Terminate(ctx); err != nil {
			logMessage(t, "Failed to terminate MariaDB: %v", err)
		}
	}
	if tc.Network != nil {
		if err := tc.Network.Remove(ctx); err != nil {
			logMessage(t, "Failed to remove network: %v", err)
		}
	}
}

func (tc *TestContainers) collectCoverage(t *testing.T) {
	ctx := context.Background()
	logMessage(t, "Collecting test coverage from container path %s to local %s...", "/app/coverage", tc.CoverageDir)

	// Ensure local coverage dir exists
	if err := os.MkdirAll(tc.CoverageDir, 0755); err != nil {
		logMessage(t, "CRITICAL: Failed to create local coverage dir %s: %v", tc.CoverageDir, err)
		return
	}

	// Log container state for diagnostics
	if insp, err := tc.PropsDBContainer.Inspect(ctx); err == nil && insp.State != nil {
		logMessage(t, "  Container state: Running=%v, Status=%s", insp.State.Running, insp.State.Status)
	}

	// DIAGNOSTIC: Force an 'ls' via Exec to verify files and sync filesystem
	exitCode, output, err := tc.PropsDBContainer.Exec(ctx, []string{"ls", "-la", "/app/coverage"})
	if err == nil {
		logMessage(t, "  Diagnostic 'ls /app/coverage' result (exit %d):\n%s", exitCode, output)
	} else {
		logMessage(t, "  Diagnostic 'ls' failed: %v", err)
	}

	// Extract the coverage data as a tar stream using the direct Docker client
	cli, err := client.New(client.FromEnv)
	if err != nil {
		logMessage(t, "CRITICAL: Failed to create Docker client for extraction: %v", err)
		return
	}
	defer func() {
		if err := cli.Close(); err != nil {
			logMessage(t, "Failed to close Docker client after coverage extraction: %v", err)
		}
	}()

	copyOptions := client.CopyFromContainerOptions{
		SourcePath: "/app/coverage",
	}
	copyResult, err := cli.CopyFromContainer(ctx, tc.PropsDBContainer.GetContainerID(), copyOptions)
	if err != nil {
		logMessage(t, "CRITICAL: CopyFromContainer failed: %v", err)
		return
	}
	defer func() {
		if err := copyResult.Content.Close(); err != nil {
			logMessage(t, "Failed to close coverage archive: %v", err)
		}
	}()
	logMessage(t, "  Docker API reports path stat: size=%d, name=%s", copyResult.Stat.Size, copyResult.Stat.Name)

	// Untar the content into the local coverage directory
	tr := tar.NewReader(copyResult.Content)
	filesExtracted := 0
	for {
		header, err := tr.Next()
		if err == io.EOF {
			logMessage(t, "  Reached end of tar stream (EOF)")
			break
		}
		if err != nil {
			logMessage(t, "ERROR: Error reading tar stream: %v", err)
			return
		}

		logMessage(t, "  Found in tar: %s (size: %d, type: %c)", header.Name, header.Size, header.Typeflag)

		// The tar from CopyFromContainer contains the requested directory as the root.
		// It can be "coverage", "coverage/", "./coverage", or full path suffix.
		name := header.Name
		relPath := ""

		if _, after, ok := strings.Cut(name, "coverage/"); ok {
			relPath = after
		} else if name == "coverage" || name == "coverage/" || name == "." || name == "./" {
			continue // Skip root
		} else {
			// Fallback: just use the name if it doesn't have the expected prefix
			relPath = name
		}

		if relPath == "" {
			continue
		}

		target := filepath.Join(tc.CoverageDir, relPath)
		logMessage(t, "  Extracting: %s -> %s", header.Name, target)

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				logMessage(t, "  ERROR: Failed to create dir %s: %v", target, err)
				return
			}
		case tar.TypeReg:
			// Ensure parent directory exists
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				logMessage(t, "  ERROR: Failed to create parent dir for %s: %v", target, err)
				return
			}

			f, err := os.OpenFile(target, os.O_CREATE|os.O_RDWR|os.O_TRUNC, os.FileMode(header.Mode))
			if err != nil {
				logMessage(t, "  ERROR: Failed to create file %s: %v", target, err)
				return
			}
			n, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				logMessage(t, "  ERROR: Failed to copy file content to %s: %v", target, copyErr)
			}
			if closeErr != nil {
				logMessage(t, "  ERROR: Failed to close file %s: %v", target, closeErr)
			}
			if copyErr != nil || closeErr != nil {
				return
			}
			logMessage(t, "  Extracted %d bytes to %s", n, target)
			filesExtracted++
		default:
			logMessage(t, "  SKIPPING: Unknown type %v for %s", header.Typeflag, header.Name)
		}
	}

	logMessage(t, "Coverage collection complete. Total files extracted: %d", filesExtracted)
}

func CreateAllTestContainers(t *testing.T) (*TestContainers, error) {
	ctx := context.Background()
	testContainers := &TestContainers{}

	debugContainer := os.Getenv("DEBUG_CONTAINER")

	// Create a network
	nw, err := network.New(ctx)
	if err != nil {
		exitWithError(t, err, "Failed to create network")
	}
	testContainers.Network = nw
	networkName := nw.Name

	// Create and start the Database container
	dbType := os.Getenv("DB_TYPE")
	dbNetworkName := os.Getenv("DB_HOST")
	tcpDbPort, err := mobyNet.ParsePort(os.Getenv("TESTCONTAINERS_DB_PORT"))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to create DB port")
	}
	dbContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        os.Getenv("TESTCONTAINERS_DB_IMAGE"),
			ExposedPorts: []string{tcpDbPort.String()},

			Env:        getDBInitEnvMap(dbType),
			WaitingFor: wait.ForListeningPort(tcpDbPort.String()).WithStartupTimeout(60 * time.Second),
			Networks:   []string{networkName},
			NetworkAliases: map[string][]string{
				networkName: {dbNetworkName},
			},
		},
		Started: true,
	})
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to start Database")
	}
	testContainers.DBContainer = dbContainer

	// Initialize the database(s)
	dbHost, _ := dbContainer.Host(ctx)
	dbPort, _ := dbContainer.MappedPort(ctx, tcpDbPort.String())
	switch dbType {
	case "postgres":
		if err := performPostgresDBInit(t, testContainers, dbHost, dbPort.Port()); err != nil {
			testContainers.Terminate(t)
			exitWithError(t, err, "Failed to initialize databases")
		}
	case "mysql", "mariadb":
		if err := performMySqlDBInit(t, testContainers, dbHost, dbPort.Port()); err != nil {
			testContainers.Terminate(t)
			exitWithError(t, err, "Failed to initialize databases")
		}
	}

	// Create and start the Authorizer container
	authzNetworkName := "authorizer"
	tcpAuthzPort, err := mobyNet.ParsePort(os.Getenv("AUTHZ_PORT"))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to create Authorizer port")
	}
	authzDbConnection := fmt.Sprintf("root:%s@tcp(%s:%s)/%s", os.Getenv("DB_ROOT_PASSWORD"), dbNetworkName, os.Getenv("TESTCONTAINERS_DB_PORT"), os.Getenv("AUTHZ_DATABASE"))
	authzLogLevel := "info"
	if debugContainer == "true" {
		authzLogLevel = "debug"
	}
	authorizerContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        os.Getenv("AUTHZ_IMAGE"),
			ExposedPorts: []string{tcpAuthzPort.String()},
			Env: map[string]string{
				"ENV":           "production",
				"CLIENT_ID":     os.Getenv("AUTHZ_CLIENT_ID"),
				"PORT":          os.Getenv("AUTHZ_PORT"),
				"DATABASE_TYPE": dbType,
				"DATABASE_NAME": os.Getenv("AUTHZ_DATABASE"),
				"DATABASE_URL":  authzDbConnection,
				"ADMIN_SECRET":  os.Getenv("AUTHZ_ADMIN_SECRET"),
				"ROLES":         "admin,user",
				"DEFAULT_ROLES": "user",
				"LOG_LEVEL":     authzLogLevel,
			},
			WaitingFor: wait.ForLog("Authorizer running at PORT:").WithStartupTimeout(10 * time.Second),
			Networks:   []string{networkName},
			NetworkAliases: map[string][]string{
				networkName: {authzNetworkName},
			},
		},
		Started: true,
	})
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to start Authorizer")
	}
	testContainers.AuthorizerContainer = authorizerContainer

	// Log the localhost and mapped ports for Authorizer for test processes
	authzHost, _ := authorizerContainer.Host(ctx)
	authzPort, _ := authorizerContainer.MappedPort(ctx, tcpAuthzPort.String())
	logMessage(t, "AUTHZ_URL=%s:%s", authzHost, authzPort.Port())

	imageName := "jam-build-propsdb-test:latest"

	// Check if image exists
	imageExists, err := imageExists(ctx, imageName)
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to check if image exists")
	}

	propsdbPortNumber := os.Getenv("PORT")
	tcpPropsdbPort, err := mobyNet.ParsePort(propsdbPortNumber)
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to create PropsDB port")
	}

	delvePortNum := "2345"

	propsdbExposedPorts := []string{tcpPropsdbPort.String()}
	if debugContainer == "true" {
		propsdbExposedPorts = append(propsdbExposedPorts, "2345/tcp")
	}

	coverageDir := os.Getenv("COVERAGE_DIR")
	collectCoverage := os.Getenv("COLLECT_COVERAGE") == "true"
	if collectCoverage && coverageDir != "" {
		testContainers.CoverageDir = coverageDir
	}

	var delvePort mobyNet.Port
	delvePort, err = mobyNet.ParsePort(delvePortNum)
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to parse Delve port")
	}

	var localAddr netip.Addr
	localAddr, err = netip.ParseAddr("127.0.0.1")
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to parse local tcp port")
	}

	hostConfigModifier := func(hostConfig *container.HostConfig) {
		if debugContainer == "true" {
			hostConfig.PortBindings = mobyNet.PortMap{
				delvePort: []mobyNet.PortBinding{
					{HostIP: localAddr, HostPort: delvePortNum},
				},
			}
			hostConfig.CapAdd = []string{"SYS_PTRACE"}
			hostConfig.SecurityOpt = []string{"apparmor:unconfined"}
		}
	}

	var waitStrategy wait.Strategy
	waitStrategy = wait.ForHTTP("/metrics").WithPort(tcpPropsdbPort.String()).WithStartupTimeout(30 * time.Second)
	if debugContainer == "true" {
		waitStrategy = wait.ForLog(fmt.Sprintf("API server listening at: [::]:%s", delvePortNum)).WithStartupTimeout(5 * time.Minute)
	}

	// Create PropsDB container request (we add to it later)
	propsdbContainerRequest := testcontainers.ContainerRequest{
		ExposedPorts: propsdbExposedPorts,
		Env: map[string]string{
			"DB_TYPE":                 dbType,
			"DB_HOST":                 dbNetworkName,
			"DB_PORT":                 os.Getenv("TESTCONTAINERS_DB_PORT"),
			"DB_APP_DATABASE":         os.Getenv("DB_APP_DATABASE"),
			"DB_APP_USER":             os.Getenv("DB_APP_USER"),
			"DB_APP_PASSWORD":         os.Getenv("DB_APP_PASSWORD"),
			"DB_USER":                 os.Getenv("DB_USER"),
			"DB_PASSWORD":             os.Getenv("DB_PASSWORD"),
			"DB_APP_CONNECTION_LIMIT": os.Getenv("DB_APP_CONNECTION_LIMIT"),
			"DB_CONNECTION_LIMIT":     os.Getenv("DB_CONNECTION_LIMIT"),
			"AUTHZ_URL":               fmt.Sprintf("http://%s:%s", authzNetworkName, os.Getenv("AUTHZ_PORT")),
			"AUTHZ_CLIENT_ID":         os.Getenv("AUTHZ_CLIENT_ID"),
			"PORT":                    propsdbPortNumber,
		},
		HostConfigModifier: hostConfigModifier,
		WaitingFor:         waitStrategy,
		Networks:           []string{networkName},
	}

	if testContainers.CoverageDir != "" {
		propsdbContainerRequest.Env["GOCOVERDIR"] = "/app/coverage"
	}

	if debugContainer == "true" {
		propsdbContainerRequest.Entrypoint = []string{
			"/usr/local/bin/dlv",
			"--listen=:2345",
			"--headless=true",
			"--api-version=2",
			"--accept-multiclient",
			"exec",
			"./jam-build-propsdb",
		}
	}

	if !imageExists {
		hostOS := "linux"
		hostPlatform := fmt.Sprintf("%s/%s", hostOS, runtime.GOARCH)

		goVersion := os.Getenv("GO_VERSION")
		if goVersion == "" {
			goVersion = "1.26" // Default fallback
		}

		propsdbBuildArgs := map[string]*string{
			"BUILDPLATFORM": &hostPlatform,
			"GO_VERSION":    &goVersion,
		}
		if debugContainer == "true" {
			propsdbBuildArgs["DEBUG"] = &debugContainer
		}
		isCoverage := "false"
		if testContainers.CoverageDir != "" {
			isCoverage = "true"
			propsdbBuildArgs["COVER"] = &isCoverage
		}

		buildContext := os.Getenv("TESTCONTAINERS_BUILD_CONTEXT")
		if buildContext == "" {
			_, filename, _, ok := runtime.Caller(0)
			if ok {
				buildContext = filepath.Join(filepath.Dir(filename), "..", "..")
			} else {
				buildContext = "../.."
			}
		}

		logMessage(t, "Image %s does not exist, building for %s...", imageName, hostPlatform)
		imageNameParts := strings.Split(imageName, ":")
		fromDockerfile := testcontainers.FromDockerfile{
			Context:    buildContext,
			Dockerfile: "Dockerfile",
			Repo:       imageNameParts[0],
			Tag:        imageNameParts[1],
			KeepImage:  true, // Keep the image so we can reuse it
			BuildArgs:  propsdbBuildArgs,
			BuildOptionsModifier: func(opts *client.ImageBuildOptions) {
				opts.Target = "runtime"
				opts.Platforms = append(opts.Platforms, ocispec.Platform{
					OS:           hostOS,
					Architecture: runtime.GOARCH,
				})
			},
			PrintBuildLog: true,
		}

		propsdbContainerRequest.FromDockerfile = fromDockerfile
	} else {
		// Add Image to PropsDB container request to reuse the existing image
		logMessage(t, "Image %s exists, reusing...", imageName)
		propsdbContainerRequest.Image = imageName
	}

	// Create and start the PropsDB container
	propsdbContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: propsdbContainerRequest,
		Started:          true,
	})
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to start PropsDB")
	}
	testContainers.PropsDBContainer = propsdbContainer

	// Log the localhost and mapped ports for PropsDB
	propsdbHost, _ := propsdbContainer.Host(ctx)
	propsdbPort, _ := propsdbContainer.MappedPort(ctx, tcpPropsdbPort.String())
	logMessage(t, "BASE_URL=%s:%s", propsdbHost, propsdbPort.Port())

	logMessage(t, "PropsDB testcontainer started successfully")
	return testContainers, nil
}

func getDBInitEnvMap(dbType string) map[string]string {
	switch dbType {
	case "postgres":
		return map[string]string{
			"POSTGRES_PASSWORD": os.Getenv("DB_APP_PASSWORD"),
			"POSTGRES_USER":     os.Getenv("DB_APP_USER"),
			"POSTGRES_DB":       os.Getenv("DB_APP_DATABASE"),
		}
	case "mariadb", "mysql":
		fallthrough
	default:
		return map[string]string{
			"MYSQL_ROOT_PASSWORD": os.Getenv("DB_ROOT_PASSWORD"),
			"MYSQL_DATABASE":      os.Getenv("DB_APP_DATABASE"),
			"MYSQL_USER":          os.Getenv("DB_APP_USER"),
			"MYSQL_PASSWORD":      os.Getenv("DB_APP_PASSWORD"),
		}
	}
}

func performMySqlDBInit(t *testing.T, testContainers *TestContainers, dbHost string, dbPort string) error {
	db, err := sql.Open("mysql", fmt.Sprintf("root:%s@tcp(%s:%s)/", os.Getenv("DB_ROOT_PASSWORD"), dbHost, dbPort))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "Failed to connect to MariaDB for setup")
	}
	defer func() {
		if err := db.Close(); err != nil {
			logMessage(t, "Failed to close database connection after setup: %v", err)
		}
	}()

	// Wait for connection to be really ready
	for range 30 {
		err = db.Ping()
		if err == nil {
			break
		}
		time.Sleep(1 * time.Second)
	}
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, "MariaDB not ready after 30 seconds")
	}

	_, err = db.Exec(fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", os.Getenv("DB_APP_DATABASE")))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to create %s", os.Getenv("DB_APP_DATABASE")))
	}
	_, err = db.Exec(fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", os.Getenv("AUTHZ_DATABASE")))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to create %s", os.Getenv("AUTHZ_DATABASE")))
	}
	_, err = db.Exec(fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'%%' IDENTIFIED BY '%s'", os.Getenv("DB_USER"), os.Getenv("DB_PASSWORD")))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to create user %s", os.Getenv("DB_USER")))
	}
	_, err = db.Exec(fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'%%' IDENTIFIED BY '%s'", os.Getenv("DB_APP_USER"), os.Getenv("DB_APP_PASSWORD")))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to create user %s", os.Getenv("DB_APP_USER")))
	}
	_, err = db.Exec(fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s.authorizer_users (id CHAR(36) NOT NULL PRIMARY KEY)", os.Getenv("AUTHZ_DATABASE")))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to create table authorizer_users in %s", os.Getenv("AUTHZ_DATABASE")))
	}
	_, err = db.Exec(fmt.Sprintf("GRANT ALL PRIVILEGES ON *.* TO 'root'@'%%' IDENTIFIED BY '%s' WITH GRANT OPTION", os.Getenv("DB_ROOT_PASSWORD")))
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to grant privileges for %s", os.Getenv("DB_APP_DATABASE")))
	}
	_, err = db.Exec("FLUSH PRIVILEGES")
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to flush privileges for %s", os.Getenv("DB_APP_DATABASE")))
	}
	err = executeSQL(db, data.InitdbMySQLTables)
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to execute %s tables init sql", os.Getenv("DB_TYPE")))
	}
	err = executeSQL(db, data.InitdbMySQLPrivileges)
	if err != nil {
		testContainers.Terminate(t)
		exitWithError(t, err, fmt.Sprintf("Failed to execute %s privileges init sql", os.Getenv("DB_TYPE")))
	}

	return nil
}

func performPostgresDBInit(_ *testing.T, _ *TestContainers, _ string, _ string) error {
	return fmt.Errorf("postgres not fully supported yet")
}

func executeSQL(db *sql.DB, sql string) error {
	lines := strings.Split(sql, "\n")

	var ncls []string
	for _, l := range lines {
		ncl := excludeComment(l)
		ncls = append(ncls, ncl)
	}

	l := strings.Join(ncls, "")
	queries := strings.Split(l, ";")
	queries = queries[:len(queries)-1]

	for _, q := range queries {
		_, err := db.Exec(q)
		if err != nil {
			return fmt.Errorf("%s : when executing > %s", err.Error(), q)
		}
	}
	return nil
}

func excludeComment(line string) string {
	d := "\""
	s := "'"
	c := "--"

	var nc string
	ck := line
	mx := len(line) + 1

	for {
		if len(ck) == 0 {
			return nc
		}

		di := strings.Index(ck, d)
		si := strings.Index(ck, s)
		ci := strings.Index(ck, c)

		if di < 0 {
			di = mx
		}
		if si < 0 {
			si = mx
		}
		if ci < 0 {
			ci = mx
		}

		var ei int

		if di < si && di < ci {
			nc += ck[:di+1]
			ck = ck[di+1:]
			ei = strings.Index(ck, d)
		} else if si < di && si < ci {
			nc += ck[:si+1]
			ck = ck[si+1:]
			ei = strings.Index(ck, s)
		} else if ci < di && ci < si {
			return nc + ck[:ci]
		} else {
			return nc + ck
		}

		nc += ck[:ei+1]
		ck = ck[ei+1:]
	}
}

func imageExists(ctx context.Context, imageName string) (bool, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return false, err
	}

	imageListResult, err := cli.ImageList(ctx, client.ImageListOptions{})
	if closeErr := cli.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("failed to close Docker client: %w", closeErr))
	}
	if err != nil {
		return false, err
	}

	for _, image := range imageListResult.Items {
		if slices.Contains(image.RepoTags, imageName) {
			return true, nil
		}
	}

	return false, nil
}

func exitWithError(t *testing.T, err error, msg string) {
	if t != nil {
		t.Fatalf(msg+": %v", err)
	} else {
		fmt.Printf(msg+": %v\n", err)
		os.Exit(1)
	}
}

func logMessage(t *testing.T, format string, args ...any) {
	if t != nil {
		t.Logf(format, args...)
	} else {
		fmt.Printf(format+"\n", args...)
	}
}
