package postgresql

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/validation"
	"github.com/lib/pq"
)

const (
	dbAllowConnsAttr       = "allow_connections"
	dbCTypeAttr            = "lc_ctype"
	dbCollationAttr        = "lc_collate"
	dbConnLimitAttr        = "connection_limit"
	dbEncodingAttr         = "encoding"
	dbIsTemplateAttr       = "is_template"
	dbNameAttr             = "name"
	dbOwnerAttr            = "owner"
	dbTablespaceAttr       = "tablespace_name"
	dbTemplateAttr         = "template"
	dbAlterObjectOwnership = "alter_object_ownership"
)

func resourcePostgreSQLDatabase() *schema.Resource {
	return &schema.Resource{
		Create: PGResourceClusterWriteFunc(resourcePostgreSQLDatabaseCreate),
		Read:   PGResourceFunc(resourcePostgreSQLDatabaseRead),
		Update: PGResourceClusterWriteFunc(resourcePostgreSQLDatabaseUpdate),
		Delete: PGResourceClusterWriteFunc(resourcePostgreSQLDatabaseDelete),
		Importer: &schema.ResourceImporter{
			StateContext: schema.ImportStatePassthroughContext,
		},

		Schema: map[string]*schema.Schema{
			dbNameAttr: {
				Type:        schema.TypeString,
				Required:    true,
				Description: "The PostgreSQL database name to connect to",
			},
			dbOwnerAttr: {
				Type:        schema.TypeString,
				Optional:    true,
				Computed:    true,
				Description: "The ROLE which owns the database",
			},
			dbTemplateAttr: {
				Type:        schema.TypeString,
				Optional:    true,
				ForceNew:    true,
				Computed:    true,
				Description: "The name of the template from which to create the new database",
			},
			dbEncodingAttr: {
				Type:             schema.TypeString,
				Optional:         true,
				Computed:         true,
				ForceNew:         true,
				DiffSuppressFunc: suppressDatabaseDefault,
				Description:      "Character set encoding to use in the new database",
			},
			dbCollationAttr: {
				Type:             schema.TypeString,
				Optional:         true,
				Computed:         true,
				ForceNew:         true,
				DiffSuppressFunc: suppressDatabaseDefault,
				Description:      "Collation order (LC_COLLATE) to use in the new database",
			},
			dbCTypeAttr: {
				Type:             schema.TypeString,
				Optional:         true,
				Computed:         true,
				ForceNew:         true,
				DiffSuppressFunc: suppressDatabaseDefault,
				Description:      "Character classification (LC_CTYPE) to use in the new database",
			},
			dbTablespaceAttr: {
				Type:             schema.TypeString,
				Optional:         true,
				Computed:         true,
				DiffSuppressFunc: suppressDatabaseDefaultTablespace,
				Description:      "The name of the tablespace that will be associated with the new database",
			},
			dbConnLimitAttr: {
				Type:         schema.TypeInt,
				Optional:     true,
				Default:      -1,
				Description:  "How many concurrent connections can be made to this database",
				ValidateFunc: validation.IntAtLeast(-1),
			},
			dbAllowConnsAttr: {
				Type:        schema.TypeBool,
				Optional:    true,
				Default:     true,
				Description: "If false then no one can connect to this database",
			},
			dbIsTemplateAttr: {
				Type:        schema.TypeBool,
				Optional:    true,
				Computed:    true,
				Description: "If true, then this database can be cloned by any user with CREATEDB privileges",
			},
			dbAlterObjectOwnership: {
				Type:        schema.TypeBool,
				Optional:    true,
				Default:     false,
				Description: "If true, the owner of already existing objects will change if the owner changes",
			},
		},
	}
}

func resourcePostgreSQLDatabaseCreate(db *DBConnection, d *schema.ResourceData) error {
	if err := createDatabase(db, d); err != nil {
		return err
	}

	d.SetId(d.Get(dbNameAttr).(string))

	return resourcePostgreSQLDatabaseReadImpl(db, d)
}

func createDatabase(db *DBConnection, d *schema.ResourceData) error {
	currentUser := db.client.config.getDatabaseUsername()
	owner := d.Get(dbOwnerAttr).(string)

	// Statements below run on conn: the pool, or the connection holding the
	// lock when an owner is set.
	var conn QueryAble = db
	if owner != "" {
		// Take a lock on db currentUser to avoid multiple database creation at the same time
		// It can fail if they grant the same owner to current at the same time as it's not done in transaction.
		setOption := db.featureSupported(featureAuthMembersSetOption)
		lockConn, release, err := lockRoleConn(db, currentUser)
		if err != nil {
			return err
		}
		defer release()
		conn = lockConn

		// The membership granted below is visible to withRolesGranted in
		// other transactions until it is revoked (#152).
		unlock := lockDatabaseMemberships(owner)
		defer unlock()

		// Needed in order to set the owner of the db if the connection user is not a
		// superuser
		ownerGranted, err := grantRoleMembership(conn, setOption, owner, currentUser)
		if err != nil {
			return err
		}
		if ownerGranted {
			defer revokeRoleMembershipDeferred(conn, setOption, owner, currentUser)
		}
	}

	dbName := d.Get(dbNameAttr).(string)
	b := bytes.NewBufferString("CREATE DATABASE ")
	fmt.Fprint(b, pq.QuoteIdentifier(dbName))

	// Handle each option individually and stream results into the query
	// buffer.
	switch v, ok := d.GetOk(dbOwnerAttr); {
	case ok:
		fmt.Fprint(b, " OWNER ", pq.QuoteIdentifier(v.(string)))
	default:
		// No owner specified in the config, default to using
		// the connecting username.
		fmt.Fprint(b, " OWNER ", pq.QuoteIdentifier(currentUser))
	}

	switch v, ok := d.GetOk(dbTemplateAttr); {
	case ok && strings.ToUpper(v.(string)) == "DEFAULT":
		fmt.Fprint(b, " TEMPLATE DEFAULT")
	case ok:
		fmt.Fprint(b, " TEMPLATE ", pq.QuoteIdentifier(v.(string)))
		// CREATE DATABASE fails while any session is connected to the
		// template, including our own idle pooled ones (only kept with
		// max_idle_connections > 0), e.g. when the template is a database
		// managed by this provider.
		evictOtherDBPool(db, v.(string))
	case v.(string) == "":
		fmt.Fprint(b, " TEMPLATE template0")
	}

	switch v, ok := d.GetOk(dbEncodingAttr); {
	case ok && strings.ToUpper(v.(string)) == "DEFAULT":
		fmt.Fprintf(b, " ENCODING DEFAULT")
	case ok:
		fmt.Fprintf(b, " ENCODING %s ", pq.QuoteLiteral(v.(string)))
	case v.(string) == "":
		fmt.Fprint(b, ` ENCODING 'UTF8'`)
	}

	// Don't specify LC_COLLATE if user didn't specify it
	// This will use the default one (usually the one defined in the template database)
	switch v, ok := d.GetOk(dbCollationAttr); {
	case ok && strings.ToUpper(v.(string)) == "DEFAULT":
		fmt.Fprintf(b, " LC_COLLATE DEFAULT")
	case ok:
		fmt.Fprintf(b, " LC_COLLATE %s ", pq.QuoteLiteral(v.(string)))
	}

	// Don't specify LC_CTYPE if user didn't specify it
	// This will use the default one (usually the one defined in the template database)
	switch v, ok := d.GetOk(dbCTypeAttr); {
	case ok && strings.ToUpper(v.(string)) == "DEFAULT":
		fmt.Fprintf(b, " LC_CTYPE DEFAULT")
	case ok:
		fmt.Fprintf(b, " LC_CTYPE %s ", pq.QuoteLiteral(v.(string)))
	}

	switch v, ok := d.GetOk(dbTablespaceAttr); {
	case ok && strings.ToUpper(v.(string)) == "DEFAULT":
		fmt.Fprint(b, " TABLESPACE DEFAULT")
	case ok:
		fmt.Fprint(b, " TABLESPACE ", pq.QuoteIdentifier(v.(string)))
	}

	if db.featureSupported(featureDBAllowConnections) {
		val := d.Get(dbAllowConnsAttr).(bool)
		fmt.Fprint(b, " ALLOW_CONNECTIONS ", val)
	}

	{
		val := d.Get(dbConnLimitAttr).(int)
		fmt.Fprint(b, " CONNECTION LIMIT ", val)
	}

	if db.featureSupported(featureDBIsTemplate) {
		val := d.Get(dbIsTemplateAttr).(bool)
		fmt.Fprint(b, " IS_TEMPLATE ", val)
	}

	sql := b.String()
	if _, err := conn.Exec(sql); err != nil {
		return fmt.Errorf("error creating database %q: %w", dbName, err)
	}

	return nil
}

func resourcePostgreSQLDatabaseDelete(db *DBConnection, d *schema.ResourceData) error {
	dbName := d.Get(dbNameAttr).(string)
	// db is connected to the provider's own database, which PostgreSQL never
	// lets us drop ("cannot drop the currently open database"). Fail before
	// blocking connections to it and terminating every other session on it,
	// including the other resources sharing our pool.
	if dbName == db.client.databaseName {
		return fmt.Errorf("cannot drop database %q: it is the database the provider connects to (provider \"database\" setting); configure the provider with another database to drop it", dbName)
	}

	currentUser := db.client.config.getDatabaseUsername()
	owner := d.Get(dbOwnerAttr).(string)

	var dropWithForce string
	// Statements below run on conn: the pool, or the connection holding the
	// lock when an owner is set.
	var conn QueryAble = db
	if owner != "" {
		setOption := db.featureSupported(featureAuthMembersSetOption)
		lockConn, release, err := lockRoleConn(db, currentUser)
		if err != nil {
			return err
		}
		defer release()
		conn = lockConn

		// See createDatabase (#152).
		unlock := lockDatabaseMemberships(owner)
		defer unlock()

		// Needed in order to set the owner of the db if the connection user is not a
		// superuser
		ownerGranted, err := grantRoleMembership(conn, setOption, owner, currentUser)
		if err != nil {
			return err
		}
		if ownerGranted {
			defer revokeRoleMembershipDeferred(conn, setOption, owner, currentUser)
		}
	}

	if db.featureSupported(featureDBIsTemplate) {
		if isTemplate := d.Get(dbIsTemplateAttr).(bool); isTemplate {
			// Template databases must have this attribute cleared before
			// they can be dropped.
			if err := doSetDBIsTemplate(db, conn, dbName, false); err != nil {
				return fmt.Errorf("error updating database IS_TEMPLATE during DROP DATABASE: %w", err)
			}
		}
	}

	if err := setDBIsTemplate(db, conn, d); err != nil {
		return err
	}

	// Close our own pooled connections to the database (only kept with
	// max_idle_connections > 0) before terminating the remaining ones.
	evictOtherDBPool(db, dbName)

	// Terminate all active connections and block new one
	if err := terminateBConnections(db, conn, dbName); err != nil {
		return err
	}

	// Drop with force only for psql 13+
	if db.featureSupported(featureForceDropDatabase) {
		dropWithForce = "WITH ( FORCE )"
	}

	sql := fmt.Sprintf("DROP DATABASE %s %s", pq.QuoteIdentifier(dbName), dropWithForce)
	if _, err := conn.Exec(sql); err != nil {
		var pqErr *pq.Error
		if db.featureSupported(featureForceDropDatabase) && errors.As(err, &pqErr) && pqErr.Code == "42501" {
			sql = fmt.Sprintf("DROP DATABASE %s", pq.QuoteIdentifier(dbName))
			if _, plainErr := conn.Exec(sql); plainErr != nil {
				return fmt.Errorf("error dropping database: %w", plainErr)
			}
		} else {
			return fmt.Errorf("error dropping database: %w", err)
		}
	}

	d.SetId("")

	return nil
}

func resourcePostgreSQLDatabaseRead(db *DBConnection, d *schema.ResourceData) error {
	return resourcePostgreSQLDatabaseReadImpl(db, d)
}

func resourcePostgreSQLDatabaseReadImpl(db *DBConnection, d *schema.ResourceData) error {
	dbId := d.Id()

	var dbName, ownerName, dbEncoding, dbCollation, dbCType string
	var dbConnLimit int
	var dbAllowConns, dbIsTemplate bool
	// ts.spcname is scanned via sql.NullString because the LEFT JOIN to
	// pg_tablespace yields NULL if the database's tablespace cannot be
	// resolved (in practice it always can). Using a LEFT JOIN keeps the row
	// instead of dropping it, which an INNER JOIN would do.
	var dbTablespaceName sql.NullString

	// All database attributes are read in a single query to avoid the extra
	// round-trips of the previous implementation (which issued four separate
	// queries against pg_database for the same row). datallowconn and
	// datistemplate exist on every supported server version, so they are always
	// selected; the per-version feature gates are applied only when writing them
	// into state (below) to preserve the previous behavior.
	query := `SELECT d.datname, ` +
		`pg_catalog.pg_get_userbyid(d.datdba), ` +
		`pg_catalog.pg_encoding_to_char(d.encoding), ` +
		`d.datcollate, d.datctype, ts.spcname, d.datconnlimit, ` +
		`d.datallowconn, d.datistemplate ` +
		`FROM pg_catalog.pg_database d ` +
		`LEFT JOIN pg_catalog.pg_tablespace ts ON d.dattablespace = ts.oid ` +
		`WHERE d.datname = $1`
	err := db.QueryRow(query, dbId).Scan(
		&dbName,
		&ownerName,
		&dbEncoding,
		&dbCollation,
		&dbCType,
		&dbTablespaceName,
		&dbConnLimit,
		&dbAllowConns,
		&dbIsTemplate,
	)
	switch {
	case err == sql.ErrNoRows:
		log.Printf("[WARN] PostgreSQL database (%q) not found", dbId)
		d.SetId("")
		return nil
	case err != nil:
		return fmt.Errorf("error reading database: %w", err)
	}

	d.Set(dbNameAttr, dbName)
	d.Set(dbOwnerAttr, ownerName)
	d.Set(dbEncodingAttr, dbEncoding)
	d.Set(dbCollationAttr, dbCollation)
	d.Set(dbCTypeAttr, dbCType)
	d.Set(dbTablespaceAttr, dbTablespaceName.String)
	d.Set(dbConnLimitAttr, dbConnLimit)
	dbTemplate := d.Get(dbTemplateAttr).(string)
	if dbTemplate == "" {
		dbTemplate = "template0"
	}
	d.Set(dbTemplateAttr, dbTemplate)

	if db.featureSupported(featureDBAllowConnections) {
		d.Set(dbAllowConnsAttr, dbAllowConns)
	}

	if db.featureSupported(featureDBIsTemplate) {
		d.Set(dbIsTemplateAttr, dbIsTemplate)
	}

	return nil
}

func resourcePostgreSQLDatabaseUpdate(db *DBConnection, d *schema.ResourceData) error {
	if err := setDBName(db, d); err != nil {
		return err
	}

	if err := setAlterOwnership(db, d); err != nil {
		return err
	}

	if err := setDBOwner(db, d); err != nil {
		return err
	}

	if err := setDBTablespace(db, d); err != nil {
		return err
	}

	if err := setDBConnLimit(db, d); err != nil {
		return err
	}

	if err := setDBAllowConns(db, d); err != nil {
		return err
	}

	if err := setDBIsTemplate(db, db, d); err != nil {
		return err
	}

	// Empty values: ALTER DATABASE name RESET configuration_parameter;

	return resourcePostgreSQLDatabaseReadImpl(db, d)
}

func setDBName(db *DBConnection, d *schema.ResourceData) error {
	if !d.HasChange(dbNameAttr) {
		return nil
	}

	oraw, nraw := d.GetChange(dbNameAttr)
	o := oraw.(string)
	n := nraw.(string)
	if n == "" {
		return errors.New("error setting database name to an empty string")
	}

	// RENAME fails while any session is connected to the database, including
	// our own idle pooled ones (only kept with max_idle_connections > 0).
	// A pool registered under the new name can only be a stale one from an
	// earlier database with that name, drop it as well.
	evictOtherDBPool(db, o)
	evictOtherDBPool(db, n)

	sql := fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", pq.QuoteIdentifier(o), pq.QuoteIdentifier(n))
	if _, err := db.Exec(sql); err != nil {
		return fmt.Errorf("error updating database name: %w", err)
	}
	d.SetId(n)

	return nil
}

// evictOtherDBPool closes this provider's pooled connections to database
// (see evictDBConnection), unless database is the one db itself is connected
// to: the statement that follows still needs that pool, and PostgreSQL refuses
// to rename, copy or drop the database of the current session anyway.
func evictOtherDBPool(db *DBConnection, database string) {
	if database == db.client.databaseName {
		return
	}
	if db.client.config.evictDBConnection(database) {
		log.Printf("[DEBUG] evicted pooled connections to database %q", database)
	}
}

func setDBOwner(db *DBConnection, d *schema.ResourceData) error {
	if !d.HasChange(dbOwnerAttr) {
		return nil
	}

	owner := d.Get(dbOwnerAttr).(string)
	if owner == "" {
		return nil
	}
	currentUser := db.client.config.getDatabaseUsername()

	setOption := db.featureSupported(featureAuthMembersSetOption)
	conn, release, err := lockRoleConn(db, currentUser)
	if err != nil {
		return err
	}
	defer release()

	dbName := d.Get(dbNameAttr).(string)

	// ALTER DATABASE ... OWNER TO also requires owning the database, i.e.
	// membership in its current owner, which a non-superuser connection role
	// usually does not have.
	currentOwner, err := getDatabaseOwner(conn, dbName)
	if err != nil {
		return fmt.Errorf("error getting current database OWNER: %w", err)
	}

	// See createDatabase (#152).
	unlock := lockDatabaseMemberships(owner, currentOwner)
	defer unlock()

	//needed in order to set the owner of the db if the connection user is not a superuser
	ownerGranted, err := grantRoleMembership(conn, setOption, owner, currentUser)
	if err != nil {
		return err
	}
	if ownerGranted {
		defer revokeRoleMembershipDeferred(conn, setOption, owner, currentUser)
	}

	currentOwnerGranted, err := grantRoleMembership(conn, setOption, currentOwner, currentUser)
	if err != nil {
		return err
	}
	if currentOwnerGranted {
		defer revokeRoleMembershipDeferred(conn, setOption, currentOwner, currentUser)
	}

	sql := fmt.Sprintf("ALTER DATABASE %s OWNER TO %s", pq.QuoteIdentifier(dbName), pq.QuoteIdentifier(owner))
	if _, err := conn.Exec(sql); err != nil {
		return fmt.Errorf("error updating database OWNER: %w", err)
	}

	return nil
}

func setAlterOwnership(db *DBConnection, d *schema.ResourceData) error {
	if !d.HasChange(dbOwnerAttr) && !d.HasChange(dbAlterObjectOwnership) {
		return nil
	}
	owner := d.Get(dbOwnerAttr).(string)
	if owner == "" {
		return nil
	}

	alterOwnership := d.Get(dbAlterObjectOwnership).(bool)
	if !alterOwnership {
		return nil
	}
	currentUser := db.client.config.getDatabaseUsername()

	dbName := d.Get(dbNameAttr).(string)

	// The memberships granted below are cluster-wide, so the lock is taken on
	// the maintenance database like in the other database operations
	// (createDatabase, setDBOwner, ...): an advisory lock only conflicts with
	// locks taken in the same database, and taking it in dbName let owner
	// changes of several databases grant and revoke the same membership at
	// the same time (#25).
	setOption := db.featureSupported(featureAuthMembersSetOption)
	conn, release, err := lockRoleConn(db, currentUser)
	if err != nil {
		return err
	}
	defer release()

	// The previous owner comes from the state when the owner changes, not
	// from pg_database: REASSIGN OWNED also reassigns shared objects, i.e.
	// every database the previous owner owns. Once the owner change of
	// another database in the same apply has run, pg_database already shows
	// the new owner for this one too, while the objects inside it still
	// belong to the previous owner.
	var currentOwner string
	if d.HasChange(dbOwnerAttr) {
		oldOwner, _ := d.GetChange(dbOwnerAttr)
		currentOwner = oldOwner.(string)
	}
	if currentOwner == "" {
		currentOwner, err = getDatabaseOwner(conn, dbName)
		if err != nil {
			return fmt.Errorf("error getting current database OWNER: %w", err)
		}
	}

	newOwner := d.Get(dbOwnerAttr).(string)

	if currentOwner == newOwner {
		return nil
	}

	// REASSIGN OWNED only affects the database it runs in, so it runs on a
	// connection to dbName, while the lock (and the memberships) stay on the
	// maintenance connection. That second connection comes from the pool of
	// dbName, never from the pool the lock connection is pinned from, so an
	// exhausted pool (max_connections) cannot make it wait forever. When
	// dbName is the maintenance database itself, both would come from the
	// same pool, so the lock connection is used, once the memberships are
	// granted on it.
	//
	// The connection to dbName is taken before the membership locks below:
	// a withRolesGranted transaction in dbName may hold the last connection
	// of that pool while it waits for them (see membershipLocks).
	var reassignTxn *sql.Tx
	if dbName != db.client.databaseName {
		targetDB, err := initConnection(db.client, dbName)
		if err != nil {
			return err
		}
		if reassignTxn, err = beginReassignTxn(targetDB); err != nil {
			return err
		}
		defer deferredRollback(reassignTxn)
	}

	// Grant and default privileges writes in dbName take the REASSIGN OWNED
	// key shared before they read the owners of their objects: they either
	// commit before REASSIGN OWNED or see its new owners (#181). It is taken
	// before the membership locks below, in the global lock order (see
	// grant_locks.go).
	if err := lockReassignOwned(conn, reassignTxn); err != nil {
		return err
	}

	// See createDatabase (#152).
	unlock := lockDatabaseMemberships(currentOwner, newOwner)
	defer unlock()

	currentOwnerGranted, err := grantRoleMembership(conn, setOption, currentOwner, currentUser)
	if err != nil {
		return err
	}
	if currentOwnerGranted {
		defer revokeRoleMembershipDeferred(conn, setOption, currentOwner, currentUser)
	}

	// REASSIGN OWNED also needs the privileges of the new owner, and since
	// PostgreSQL 16 the right to SET ROLE to it. The membership a CREATEROLE
	// role gets in the roles it creates has neither by default
	// (createrole_self_grant), isMemberOfRole does not count it, and the
	// explicit GRANT gets SET (and INHERIT) by default.
	newOwnerGranted, err := grantRoleMembership(conn, setOption, newOwner, currentUser)
	if err != nil {
		return err
	}
	if newOwnerGranted {
		defer revokeRoleMembershipDeferred(conn, setOption, newOwner, currentUser)
	}

	if reassignTxn == nil {
		if reassignTxn, err = beginReassignTxn(conn); err != nil {
			return err
		}
		defer deferredRollback(reassignTxn)
	}

	query := fmt.Sprintf("REASSIGN OWNED BY %s TO %s", pq.QuoteIdentifier(currentOwner), pq.QuoteIdentifier(newOwner))
	if _, err := reassignTxn.Exec(query); err != nil {
		return fmt.Errorf("error reassigning objects owned by '%s': %w", currentOwner, err)
	}

	if err := reassignTxn.Commit(); err != nil {
		return fmt.Errorf("error committing reassign: %w", err)
	}
	return nil
}

// suppressDatabaseDefault suppresses the diff between "DEFAULT" in the config
// and the value the server actually picked for encoding, lc_collate and
// lc_ctype. CREATE DATABASE resolves DEFAULT from the template and Read stores
// the real value, so without this the database would be replaced on every
// plan. An empty old value means the database does not exist yet.
func suppressDatabaseDefault(_, old, new string, _ *schema.ResourceData) bool {
	return strings.EqualFold(new, "DEFAULT") && old != ""
}

// suppressDatabaseDefaultTablespace suppresses the diff between
// tablespace_name = "DEFAULT" and the pg_default tablespace Read stores for it.
// Any other tablespace in state is a real change back to the default.
func suppressDatabaseDefaultTablespace(_, old, new string, _ *schema.ResourceData) bool {
	return strings.EqualFold(new, "DEFAULT") && old == "pg_default"
}

// lockReassignOwned takes the REASSIGN OWNED key of the database exclusively:
// in reassignTxn when REASSIGN OWNED runs on a connection to the database, or
// else on the session of conn, which is connected to it and releases its
// advisory locks with pg_advisory_unlock_all (lockRoleConn).
// statement_timeout is disabled while it waits.
func lockReassignOwned(conn *singleConn, reassignTxn *sql.Tx) error {
	key := reassignOwnedLockKey(false)
	if reassignTxn != nil {
		// beginReassignTxn disabled statement_timeout in reassignTxn.
		if _, err := reassignTxn.Exec("SELECT " + key.call()); err != nil {
			return fmt.Errorf("could not get the REASSIGN OWNED lock: %w", err)
		}
		return nil
	}
	if _, err := conn.Exec("SET statement_timeout = 0"); err != nil {
		return fmt.Errorf("could not disable statement_timeout: %w", err)
	}
	if _, err := conn.Exec(fmt.Sprintf("SELECT pg_advisory_lock(%d, %d)", key.namespace, key.key)); err != nil {
		return fmt.Errorf("could not get the REASSIGN OWNED lock: %w", err)
	}
	if _, err := conn.Exec("RESET statement_timeout"); err != nil {
		return fmt.Errorf("could not restore statement_timeout: %w", err)
	}
	return nil
}

// beginReassignTxn starts the transaction REASSIGN OWNED runs in.
func beginReassignTxn(db interface{ Begin() (*sql.Tx, error) }) (*sql.Tx, error) {
	txn, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("could not start transaction: %w", err)
	}
	// REASSIGN used to run in the pgLockRole transaction, which had
	// statement_timeout disabled.
	if _, err := txn.Exec("SET LOCAL statement_timeout = 0"); err != nil {
		deferredRollback(txn)
		return nil, fmt.Errorf("could not disable statement_timeout: %w", err)
	}
	return txn, nil
}

func setDBTablespace(db QueryAble, d *schema.ResourceData) error {
	if !d.HasChange(dbTablespaceAttr) {
		return nil
	}

	tbspName := d.Get(dbTablespaceAttr).(string)
	dbName := d.Get(dbNameAttr).(string)
	// ALTER DATABASE has no RESET TABLESPACE (RESET only takes configuration
	// parameters), so moving back to the default means pg_default.
	if tbspName == "" || strings.EqualFold(tbspName, "DEFAULT") {
		tbspName = "pg_default"
	}
	sql := fmt.Sprintf("ALTER DATABASE %s SET TABLESPACE %s", pq.QuoteIdentifier(dbName), pq.QuoteIdentifier(tbspName))

	if _, err := db.Exec(sql); err != nil {
		return fmt.Errorf("error updating database TABLESPACE: %w", err)
	}

	return nil
}

func setDBConnLimit(db QueryAble, d *schema.ResourceData) error {
	if !d.HasChange(dbConnLimitAttr) {
		return nil
	}

	connLimit := d.Get(dbConnLimitAttr).(int)
	dbName := d.Get(dbNameAttr).(string)
	sql := fmt.Sprintf("ALTER DATABASE %s CONNECTION LIMIT = %d", pq.QuoteIdentifier(dbName), connLimit)
	if _, err := db.Exec(sql); err != nil {
		return fmt.Errorf("error updating database CONNECTION LIMIT: %w", err)
	}

	return nil
}

func setDBAllowConns(db *DBConnection, d *schema.ResourceData) error {
	if !d.HasChange(dbAllowConnsAttr) {
		return nil
	}

	if !db.featureSupported(featureDBAllowConnections) {
		return fmt.Errorf("PostgreSQL client is talking with a server (%q) that does not support database ALLOW_CONNECTIONS", db.version.String())
	}

	allowConns := d.Get(dbAllowConnsAttr).(bool)
	dbName := d.Get(dbNameAttr).(string)
	sql := fmt.Sprintf("ALTER DATABASE %s ALLOW_CONNECTIONS %t", pq.QuoteIdentifier(dbName), allowConns)
	if _, err := db.Exec(sql); err != nil {
		return fmt.Errorf("error updating database ALLOW_CONNECTIONS: %w", err)
	}

	return nil
}

func setDBIsTemplate(db *DBConnection, conn QueryAble, d *schema.ResourceData) error {
	if !d.HasChange(dbIsTemplateAttr) {
		return nil
	}

	if err := doSetDBIsTemplate(db, conn, d.Get(dbNameAttr).(string), d.Get(dbIsTemplateAttr).(bool)); err != nil {
		return fmt.Errorf("error updating database IS_TEMPLATE: %w", err)
	}

	return nil
}

func doSetDBIsTemplate(db *DBConnection, conn QueryAble, dbName string, isTemplate bool) error {
	if !db.featureSupported(featureDBIsTemplate) {
		return fmt.Errorf("PostgreSQL client is talking with a server (%q) that does not support database IS_TEMPLATE", db.version.String())
	}

	sql := fmt.Sprintf("ALTER DATABASE %s IS_TEMPLATE %t", pq.QuoteIdentifier(dbName), isTemplate)
	if _, err := conn.Exec(sql); err != nil {
		return fmt.Errorf("error updating database IS_TEMPLATE: %w", err)
	}

	return nil
}

func terminateBConnections(db *DBConnection, conn QueryAble, dbName string) error {
	var terminateSql string

	if db.featureSupported(featureDBAllowConnections) {
		alterSql := fmt.Sprintf("ALTER DATABASE %s ALLOW_CONNECTIONS false", pq.QuoteIdentifier(dbName))

		if _, err := conn.Exec(alterSql); err != nil {
			return fmt.Errorf("error blocking connections to database: %w", err)
		}
	}
	pid := "procpid"
	if db.featureSupported(featurePid) {
		pid = "pid"
	}
	terminateSql = fmt.Sprintf(
		"SELECT pg_terminate_backend(%s) FROM pg_stat_activity WHERE datname = %s AND %s <> pg_backend_pid() AND pg_has_role(usesysid, 'USAGE')",
		pid,
		pq.QuoteLiteral(dbName),
		pid,
	)
	if _, err := conn.Exec(terminateSql); err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "42501" {
			return nil
		}
		return fmt.Errorf("error terminating database connections: %w", err)
	}

	return nil
}
