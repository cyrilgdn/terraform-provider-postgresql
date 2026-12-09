---
layout: "postgresql"
page_title: "PostgreSQL: postgresql_databases"
sidebar_current: "docs-postgresql-data-source-postgresql_databases"
description: |-
  Retrieves a list of database names from a PostgreSQL server.
---

# postgresql\_databases

The ``postgresql_databases`` data source retrieves a list of database names from the PostgreSQL server.


## Usage

```hcl
data "postgresql_databases" "my_databases" {
}

```

## Argument Reference

* `include_system_databases` - (Optional) Determines whether to include system (template) databases, such as ``template0`` and ``template1``. Defaults to ``false``.

## Attributes Reference

The following attributes are exported:

* `databases` - A list of database names on the server, sorted by name. The list is empty if no databases are found.
