package postgresql

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func TestAccPostgresqlDataSourceDatabases(t *testing.T) {
	skipIfNotAcc(t)

	dbSuffix, teardown := setupTestDatabase(t, true, true)
	defer teardown()

	dbName, _ := getTestDBNames(dbSuffix)

	// Other tests may create databases concurrently, so only check for
	// databases we know exist (or must not be listed) rather than exact counts.
	resource.Test(t, resource.TestCase{
		PreCheck:  func() { testAccPreCheck(t) },
		Providers: testAccProviders,
		Steps: []resource.TestStep{
			{
				Config: testAccPostgresqlDataSourceDatabasesConfig,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckTypeSetElemAttr("data.postgresql_databases.default", "databases.*", dbName),
					resource.TestCheckTypeSetElemAttr("data.postgresql_databases.default", "databases.*", "postgres"),
					testAccCheckDatabasesListExcludes("data.postgresql_databases.default", "template0"),
					testAccCheckDatabasesListExcludes("data.postgresql_databases.default", "template1"),

					resource.TestCheckTypeSetElemAttr("data.postgresql_databases.system_true", "databases.*", dbName),
					resource.TestCheckTypeSetElemAttr("data.postgresql_databases.system_true", "databases.*", "postgres"),
					resource.TestCheckTypeSetElemAttr("data.postgresql_databases.system_true", "databases.*", "template0"),
					resource.TestCheckTypeSetElemAttr("data.postgresql_databases.system_true", "databases.*", "template1"),
				),
			},
		},
	})
}

func testAccCheckDatabasesListExcludes(resourceName, database string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("resource not found: %s", resourceName)
		}
		for key, value := range rs.Primary.Attributes {
			if key != "databases.#" && strings.HasPrefix(key, "databases.") && value == database {
				return fmt.Errorf("%s: expected %q not to be listed in databases", resourceName, database)
			}
		}
		return nil
	}
}

const testAccPostgresqlDataSourceDatabasesConfig = `
data "postgresql_databases" "default" {
}

data "postgresql_databases" "system_true" {
	include_system_databases = true
}
`
