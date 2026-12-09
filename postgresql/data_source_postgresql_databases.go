package postgresql

import (
	"fmt"
	"log"
	"strconv"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

var databaseQueries = map[string]string{
	"query_include_system_databases": `
	SELECT datname
	FROM pg_catalog.pg_database
	ORDER BY datname
	`,
	"query_exclude_system_databases": `
	SELECT datname
	FROM pg_catalog.pg_database
	WHERE NOT datistemplate
	ORDER BY datname
	`,
}

func dataSourcePostgreSQLDatabases() *schema.Resource {
	return &schema.Resource{
		Read: PGResourceFunc(dataSourcePostgreSQLDatabasesRead),
		Schema: map[string]*schema.Schema{
			"include_system_databases": {
				Type:        schema.TypeBool,
				Default:     false,
				Optional:    true,
				Description: "Determines whether to include system (template) databases such as template0 and template1",
			},
			"databases": {
				Type:        schema.TypeList,
				Computed:    true,
				Elem:        &schema.Schema{Type: schema.TypeString},
				Description: "The list of PostgreSQL databases retrieved by this data source, sorted by name",
			},
		},
	}
}

func dataSourcePostgreSQLDatabasesRead(db *DBConnection, d *schema.ResourceData) error {
	includeSystemDatabases := d.Get("include_system_databases").(bool)

	query := databaseQueries["query_exclude_system_databases"]
	if includeSystemDatabases {
		query = databaseQueries["query_include_system_databases"]
	}

	rows, err := db.Query(query)
	if err != nil {
		return fmt.Errorf("could not list databases: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("error closing rows: %v", err)
		}
	}()

	var databases []string

	for rows.Next() {
		var database string
		if err := rows.Scan(&database); err != nil {
			return fmt.Errorf("could not scan database name: %w", err)
		}
		databases = append(databases, database)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("error iterating over databases: %w", err)
	}

	if err := d.Set("databases", databases); err != nil {
		return fmt.Errorf("could not set databases: %w", err)
	}
	d.SetId("databases_" + strconv.FormatBool(includeSystemDatabases))

	return nil
}
