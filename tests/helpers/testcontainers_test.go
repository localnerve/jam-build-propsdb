package helpers

import (
	"reflect"
	"testing"
)

func TestGetDBInitEnvMap(t *testing.T) {
	t.Setenv("DB_ROOT_PASSWORD", "root")
	t.Setenv("DB_APP_PASSWORD", "password")
	t.Setenv("DB_APP_USER", "user")
	t.Setenv("DB_APP_DATABASE", "database")

	mysqlEnv := map[string]string{
		"MYSQL_ROOT_PASSWORD": "root",
		"MYSQL_DATABASE":      "database",
		"MYSQL_USER":          "user",
		"MYSQL_PASSWORD":      "password",
	}
	postgresEnv := map[string]string{
		"POSTGRES_PASSWORD": "password",
		"POSTGRES_USER":     "user",
		"POSTGRES_DB":       "database",
	}

	for _, tt := range []struct {
		dbType string
		want   map[string]string
	}{
		{"mysql", mysqlEnv},
		{"mariadb", mysqlEnv},
		{"", mysqlEnv},
		{"other", mysqlEnv},
		{"postgres", postgresEnv},
	} {
		t.Run(tt.dbType, func(t *testing.T) {
			if got := getDBInitEnvMap(tt.dbType); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("getDBInitEnvMap(%q) = %v, want %v", tt.dbType, got, tt.want)
			}
		})
	}
}
