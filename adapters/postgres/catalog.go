package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
)

// Catalog is what Rizome reads from one database: typed objects (for
// rendering SQL) and the node graph (for hashing and ordering).
//
// Definitions come from Postgres's own pg_get_* functions on both sides,
// which is what makes source files and live catalogs hash the same (GR-5):
// source files are built on a scratch database first and read back.
type Catalog struct {
	Graph      *graph.Graph
	Tables     map[string]*Table
	Indexes    map[string]*Index
	Views      map[string]*View
	Functions  map[string]*Function
	Triggers   map[string]*Trigger
	Extensions map[string]*Extension
	Schemas    map[string]*Schema
	Major      int

	oids map[objKey]string // catalog object -> node ID
}

// Table is a table with its column and constraint nodes.
type Table struct {
	ID, Schema, Name, Options string
	Columns                   []*Column
	Constraints               []*Constraint // table-level constraint and fk nodes
}

// Column is a column node; Inline holds the constraints folded into it.
type Column struct {
	ID, Table, Name          string
	Type, Collation, Default string
	Identity, Generated      string
	NotNull                  bool
	Inline                   []*Constraint
	num                      int
	seq                      string // sequence the column owns and takes its default from (serial)
	seqPlain                 bool   // that sequence has serial's default settings
}

// Constraint is a constraint (own node, or folded into a column).
type Constraint struct {
	ID, Table, Name string
	Type            string // p u c x f
	Def             string // pg_get_constraintdef
	cols, col1      int
}

// Index is a standalone index node (not backing a constraint).
type Index struct {
	ID, Table, Def string
	Valid          bool
}

// View is a view node.
type View struct {
	ID, Schema, Name, Query, Options string
	Columns                          [][2]string
}

// Function is a function node.
type Function struct {
	ID, Def, Result, ACL, Lang, Body string
	oid                              int64
}

// Trigger is a trigger node.
type Trigger struct {
	ID, Table, Def, Enabled string
	tableOID                int64
}

// Schema is a (non-public) schema node.
type Schema struct{ ID, Name string }

// Extension is an extension node.
type Extension struct{ ID, Schema, Name, Version string }

type objKey struct {
	class string
	oid   int64
	sub   int
}

// userSchemas filters out system schemas and rizome's own.
const userSchemas = `n.nspname NOT IN ('pg_catalog','information_schema','pg_toast','` + StateSchema + `','` + ToolsSchema + `')
  AND n.nspname NOT LIKE 'pg_temp_%' AND n.nspname NOT LIKE 'pg_toast_temp_%'`

func notExtMember(class, oid string) string {
	return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM pg_depend x WHERE x.classid = '%s'::regclass AND x.objid = %s AND x.deptype = 'e')`, class, oid)
}

// Declared tells ReadCatalog which constraints are their own nodes. Nil
// means "no source": fold single-column constraints with Postgres's
// default name into their column, as an inline constraint would be.
type Declared func(id string) bool

// ReadCatalog reads every user object from db.
func ReadCatalog(ctx context.Context, db *sql.DB, declared Declared) (*Catalog, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	// Unqualified names in pg_get_* output depend on search_path; pin it.
	if _, err := conn.ExecContext(ctx, "SET search_path = public"); err != nil {
		return nil, err
	}
	return readCatalog(ctx, conn, declared)
}

// ReadCatalogTx reads the catalog inside a transaction (sees its changes).
func ReadCatalogTx(ctx context.Context, tx *sql.Tx, declared Declared) (*Catalog, error) {
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path = public"); err != nil {
		return nil, err
	}
	return readCatalog(ctx, tx, declared)
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readCatalog(ctx context.Context, conn queryer, declared Declared) (*Catalog, error) {
	var err error
	c := &Catalog{Graph: graph.New(), Tables: map[string]*Table{}, Indexes: map[string]*Index{}, Views: map[string]*View{},
		Functions: map[string]*Function{}, Triggers: map[string]*Trigger{}, Extensions: map[string]*Extension{}, Schemas: map[string]*Schema{},
		oids: map[objKey]string{}}
	var v int
	if err := conn.QueryRowContext(ctx, "SELECT current_setting('server_version_num')::int").Scan(&v); err != nil {
		return nil, err
	}
	c.Major = v / 10000
	q := func(query string, scan func(*sql.Rows) error) error {
		rows, err := conn.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("read catalog: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	// Schemas (public always exists and is not a node).
	err = q(`SELECT n.oid::bigint, n.nspname FROM pg_namespace n
		WHERE n.nspname <> 'public' AND `+userSchemas+` AND `+notExtMember("pg_namespace", "n.oid")+` ORDER BY 2`, func(r *sql.Rows) error {
		var oid int64
		sc := &Schema{}
		if err := r.Scan(&oid, &sc.Name); err != nil {
			return err
		}
		sc.ID = model.ID(model.KindSchema, sc.Name, sc.Name, "")
		c.Schemas[sc.ID] = sc
		c.oids[objKey{"pg_namespace", oid, 0}] = sc.ID
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Extensions.
	err = q(`SELECT e.oid::bigint, n.nspname, e.extname, e.extversion FROM pg_extension e
		JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname NOT IN ('plpgsql', 'plpgsql_check') ORDER BY 3`, func(r *sql.Rows) error {
		var oid int64
		e := &Extension{}
		if err := r.Scan(&oid, &e.Schema, &e.Name, &e.Version); err != nil {
			return err
		}
		e.ID = model.ID(model.KindExtension, e.Schema, e.Name, "")
		c.Extensions[e.ID] = e
		c.oids[objKey{"pg_extension", oid, 0}] = e.ID
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Tables and views.
	relOID := map[int64]string{}
	err = q(`SELECT c.oid::bigint, c.relkind::text, n.nspname, c.relname, coalesce(array_to_string(c.reloptions, ','), '')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'v') AND NOT c.relispartition AND `+userSchemas+` AND `+notExtMember("pg_class", "c.oid")+`
		ORDER BY 3, 4`, func(r *sql.Rows) error {
		var oid int64
		var kind, schema, name, opts string
		if err := r.Scan(&oid, &kind, &schema, &name, &opts); err != nil {
			return err
		}
		if kind == "r" {
			t := &Table{ID: model.ID(model.KindTable, schema, name, ""), Schema: schema, Name: name, Options: opts}
			c.Tables[t.ID] = t
			relOID[oid] = t.ID
		} else {
			vw := &View{ID: model.ID(model.KindView, schema, name, ""), Schema: schema, Name: name, Options: opts}
			c.Views[vw.ID] = vw
			relOID[oid] = vw.ID
		}
		c.oids[objKey{"pg_class", oid, 0}] = relOID[oid]
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Columns (of tables and views).
	colByNum := map[int64]map[int]*Column{}
	err = q(`SELECT a.attrelid::bigint, a.attnum, a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
		coalesce(pg_get_expr(d.adbin, d.adrelid), ''), a.attidentity::text, a.attgenerated::text,
		CASE WHEN a.attcollation <> t.typcollation THEN coalesce(co.collname, '') ELSE '' END,
		coalesce(sq.relname, ''), coalesce(sq.plain, true)
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		LEFT JOIN pg_collation co ON co.oid = a.attcollation
		LEFT JOIN LATERAL (SELECT s.relname, (q.seqstart = 1 AND q.seqincrement = 1 AND q.seqmin = 1 AND q.seqcache = 1
				AND NOT q.seqcycle AND q.seqmax = CASE t.typname WHEN 'int2' THEN 32767 WHEN 'int4' THEN 2147483647 ELSE 9223372036854775807 END) AS plain
			FROM pg_depend dp JOIN pg_class s ON s.oid = dp.objid AND s.relkind = 'S' JOIN pg_sequence q ON q.seqrelid = s.oid
			WHERE dp.classid = 'pg_class'::regclass AND dp.refclassid = 'pg_class'::regclass AND dp.refobjid = a.attrelid
			AND dp.refobjsubid = a.attnum AND dp.deptype = 'a'
			AND pg_get_expr(d.adbin, d.adrelid) = 'nextval(' || quote_literal(s.oid::regclass::text) || '::regclass)') sq ON true
		WHERE c.relkind IN ('r', 'v') AND a.attnum > 0 AND NOT a.attisdropped AND `+userSchemas+`
		ORDER BY 1, 2`, func(r *sql.Rows) error {
		var rel int64
		col := &Column{}
		if err := r.Scan(&rel, &col.num, &col.Name, &col.Type, &col.NotNull, &col.Default, &col.Identity, &col.Generated, &col.Collation, &col.seq, &col.seqPlain); err != nil {
			return err
		}
		owner := relOID[rel]
		if t := c.Tables[owner]; t != nil {
			col.Table = t.ID
			col.ID = model.ID(model.KindColumn, t.Schema, t.Name, col.Name)
			t.Columns = append(t.Columns, col)
			if colByNum[rel] == nil {
				colByNum[rel] = map[int]*Column{}
			}
			colByNum[rel][col.num] = col
			c.oids[objKey{"pg_class", rel, col.num}] = col.ID
		} else if vw := c.Views[owner]; vw != nil {
			vw.Columns = append(vw.Columns, [2]string{col.Name, col.Type})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Constraints. NOT NULL constraints (PG18 'n') are read from attnotnull.
	err = q(`SELECT co.oid::bigint, co.conrelid::bigint, co.conname, co.contype::text, pg_get_constraintdef(co.oid, true),
		coalesce(array_length(co.conkey, 1), 0), coalesce(co.conkey[1], 0), co.conindid::bigint
		FROM pg_constraint co JOIN pg_class c ON c.oid = co.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE co.contype IN ('p', 'u', 'c', 'x', 'f') AND c.relkind = 'r' AND `+userSchemas+`
		ORDER BY 2, 3`, func(r *sql.Rows) error {
		var oid, rel, idx int64
		k := &Constraint{}
		if err := r.Scan(&oid, &rel, &k.Name, &k.Type, &k.Def, &k.cols, &k.col1, &idx); err != nil {
			return err
		}
		t := c.Tables[relOID[rel]]
		if t == nil {
			return nil
		}
		k.Table = t.ID
		kind := model.KindConstraint
		if k.Type == "f" {
			kind = model.KindFK
		}
		k.ID = model.ID(kind, t.Schema, t.Name, k.Name)
		node := k.ID
		col := colByNum[rel][k.col1]
		fold := k.Type != "f" && k.cols == 1 && col != nil
		if fold {
			if declared != nil {
				fold = !declared(k.ID)
			} else {
				fold = k.Name == defaultConstraintName(k.Type, t.Name, col.Name)
			}
		}
		if fold {
			col.Inline = append(col.Inline, k)
			node = col.ID
		} else {
			t.Constraints = append(t.Constraints, k)
		}
		c.oids[objKey{"pg_constraint", oid, 0}] = node
		if idx != 0 && k.Type != "f" {
			c.oids[objKey{"pg_class", idx, 0}] = node
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Standalone indexes.
	err = q(`SELECT i.indexrelid::bigint, i.indrelid::bigint, n.nspname, ic.relname, pg_get_indexdef(i.indexrelid), i.indisvalid
		FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid JOIN pg_namespace n ON n.oid = ic.relnamespace
		JOIN pg_class tc ON tc.oid = i.indrelid
		WHERE tc.relkind = 'r' AND `+userSchemas+`
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint co WHERE co.conindid = i.indexrelid AND co.conrelid = i.indrelid AND co.contype IN ('p', 'u', 'x'))
		ORDER BY 3, 4`, func(r *sql.Rows) error {
		var oid, rel int64
		var schema, name string
		ix := &Index{}
		if err := r.Scan(&oid, &rel, &schema, &name, &ix.Def, &ix.Valid); err != nil {
			return err
		}
		if c.Tables[relOID[rel]] == nil {
			return nil
		}
		ix.ID = model.ID(model.KindIndex, schema, name, "")
		ix.Table = relOID[rel]
		c.Indexes[ix.ID] = ix
		c.oids[objKey{"pg_class", oid, 0}] = ix.ID
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Views: definition and rewrite rules (what pg_depend points at).
	err = q(`SELECT c.oid::bigint, pg_get_viewdef(c.oid, true), r.oid::bigint
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_rewrite r ON r.ev_class = c.oid AND r.rulename = '_RETURN'
		WHERE c.relkind = 'v' AND `+userSchemas, func(r *sql.Rows) error {
		var oid, rule int64
		var def string
		if err := r.Scan(&oid, &def, &rule); err != nil {
			return err
		}
		if vw := c.Views[relOID[oid]]; vw != nil {
			vw.Query = strings.TrimSuffix(strings.TrimSpace(def), ";")
			c.oids[objKey{"pg_rewrite", rule, 0}] = vw.ID
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Functions.
	err = q(`SELECT p.oid::bigint, n.nspname, p.proname,
		coalesce((SELECT string_agg(format_type(t, NULL), ',' ORDER BY o) FROM unnest(p.proargtypes::oid[]) WITH ORDINALITY u(t, o)), ''),
		pg_get_functiondef(p.oid), pg_get_function_result(p.oid),
		`+aclList("coalesce(p.proacl, acldefault('f', p.proowner))")+`, `+aclList("acldefault('f', p.proowner)")+`,
		l.lanname, coalesce(p.prosrc, '')
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace JOIN pg_language l ON l.oid = p.prolang
		WHERE p.prokind = 'f' AND `+userSchemas+` AND `+notExtMember("pg_proc", "p.oid")+`
		ORDER BY 2, 3, 4`, func(r *sql.Rows) error {
		var schema, name, args, defACL string
		f := &Function{}
		if err := r.Scan(&f.oid, &schema, &name, &args, &f.Def, &f.Result, &f.ACL, &defACL, &f.Lang, &f.Body); err != nil {
			return err
		}
		switch f.ACL {
		case defACL:
			f.ACL = "" // default privileges (EXECUTE to PUBLIC)
		case "":
			f.ACL = aclNone // everything revoked
		}
		f.ID = model.ID(model.KindFunction, schema, name+"("+args+")", "")
		c.Functions[f.ID] = f
		c.oids[objKey{"pg_proc", f.oid, 0}] = f.ID
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Triggers.
	err = q(`SELECT t.oid::bigint, t.tgrelid::bigint, t.tgname, pg_get_triggerdef(t.oid, true), t.tgenabled::text
		FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT t.tgisinternal AND `+userSchemas+` ORDER BY 2, 3`, func(r *sql.Rows) error {
		var oid int64
		var name string
		tg := &Trigger{}
		if err := r.Scan(&oid, &tg.tableOID, &name, &tg.Def, &tg.Enabled); err != nil {
			return err
		}
		t := c.Tables[relOID[tg.tableOID]]
		if t == nil {
			return nil
		}
		tg.ID = model.ID(model.KindTrigger, t.Schema, t.Name, name)
		tg.Table = t.ID
		c.Triggers[tg.ID] = tg
		c.oids[objKey{"pg_trigger", oid, 0}] = tg.ID
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Types: extension types, table row types and arrays resolve to nodes.
	extOf := map[int64]int64{}
	err = q(`SELECT objid::bigint, refobjid::bigint FROM pg_depend
		WHERE classid = 'pg_type'::regclass AND refclassid = 'pg_extension'::regclass AND deptype = 'e'`, func(r *sql.Rows) error {
		var t, e int64
		if err := r.Scan(&t, &e); err != nil {
			return err
		}
		extOf[t] = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = q(`SELECT oid::bigint, typelem::bigint, typrelid::bigint FROM pg_type WHERE oid >= 16384`, func(r *sql.Rows) error {
		var t, elem, rel int64
		if err := r.Scan(&t, &elem, &rel); err != nil {
			return err
		}
		base := t
		if elem != 0 {
			base = elem
		}
		switch {
		case extOf[base] != 0:
			c.oids[objKey{"pg_type", t, 0}] = c.oids[objKey{"pg_extension", extOf[base], 0}]
		case rel != 0 && relOID[rel] != "":
			c.oids[objKey{"pg_type", t, 0}] = relOID[rel]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Column defaults resolve to their column.
	err = q(`SELECT oid::bigint, adrelid::bigint, adnum FROM pg_attrdef`, func(r *sql.Rows) error {
		var oid, rel int64
		var num int
		if err := r.Scan(&oid, &rel, &num); err != nil {
			return err
		}
		if col := colByNum[rel][num]; col != nil {
			c.oids[objKey{"pg_attrdef", oid, 0}] = col.ID
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	c.buildNodes()

	// Edges Postgres records itself (GR-2, FN-1).
	err = q(`SELECT classid::regclass::text, objid::bigint, objsubid, refclassid::regclass::text, refobjid::bigint, refobjsubid
		FROM pg_depend WHERE deptype IN ('n', 'a') AND objid >= 16384 AND refobjid >= 16384`, func(r *sql.Rows) error {
		var from, to objKey
		if err := r.Scan(&from.class, &from.oid, &from.sub, &to.class, &to.oid, &to.sub); err != nil {
			return err
		}
		c.Graph.Use(c.resolve(from), c.resolve(to))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// resolve maps a pg_depend reference to a node ID ("" if not a node).
func (c *Catalog) resolve(k objKey) string {
	if id, ok := c.oids[k]; ok {
		return id
	}
	if k.sub != 0 {
		// e.g. a view column: the view itself
		return c.oids[objKey{k.class, k.oid, 0}]
	}
	return ""
}

// aclNone marks an ACL with no entries besides the owner's.
const aclNone = "none"

// grants returns the explicit "grantee=PRIVILEGE[*]" entries ("" = default).
func (f *Function) grants() []string {
	if f.ACL == "" || f.ACL == aclNone {
		return nil
	}
	return strings.Split(f.ACL, ",")
}

// grantSQL sets f's privileges from scratch: revoke the default, then grant.
func (f *Function) grantSQL() []string {
	sig := strings.TrimPrefix(f.ID, "function:")
	out := []string{"REVOKE ALL ON FUNCTION " + sig + " FROM PUBLIC"}
	for _, e := range f.grants() {
		who, priv, _ := strings.Cut(e, "=")
		q := "GRANT " + strings.TrimSuffix(priv, "*") + " ON FUNCTION " + sig + " TO " + who
		if strings.HasSuffix(priv, "*") {
			q += " WITH GRANT OPTION"
		}
		out = append(out, q)
	}
	return out
}

// aclList renders an ACL as sorted "grantee=PRIVILEGE[*]" entries without
// the owner's own rows, so it reads the same whoever owns the object
// (scratch and targets have different owners).
func aclList(acl string) string {
	return `coalesce((SELECT string_agg(e, ',' ORDER BY e) FROM (
		SELECT CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(a.grantee)) END
		       || '=' || a.privilege_type || CASE WHEN a.is_grantable THEN '*' ELSE '' END AS e
		FROM aclexplode(` + acl + `) a WHERE a.grantee <> p.proowner) x), '')`
}

func defaultConstraintName(contype, table, col string) string {
	switch contype {
	case "p":
		return table + "_pkey"
	case "u":
		return table + "_" + col + "_key"
	case "c":
		return table + "_" + col + "_check"
	case "x":
		return table + "_" + col + "_excl"
	}
	return ""
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// buildNodes turns typed objects into graph nodes with canonical
// definitions, plus the parent edges (column -> table and so on).
func (c *Catalog) buildNodes() {
	g := c.Graph
	add := func(id string, k model.Kind, def, iface any) {
		d := mustJSON(def)
		i := d
		if iface != nil {
			i = mustJSON(iface)
		}
		g.Add(&graph.Node{ID: id, Kind: k, Def: d, Iface: i})
	}
	for _, sc := range c.Schemas {
		add(sc.ID, model.KindSchema, map[string]string{"name": sc.Name}, nil)
	}
	for _, e := range c.Extensions {
		add(e.ID, model.KindExtension, map[string]string{"name": e.Name, "schema": e.Schema}, map[string]string{"name": e.Name})
	}
	for _, t := range c.Tables {
		add(t.ID, model.KindTable, map[string]string{"options": t.Options}, map[string]string{})
		for _, col := range t.Columns {
			inline := make([][2]string, 0, len(col.Inline))
			for _, k := range col.Inline {
				inline = append(inline, [2]string{k.Name, k.Def})
			}
			slices.SortFunc(inline, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
			add(col.ID, model.KindColumn, map[string]any{
				"type": col.Type, "collation": col.Collation, "not_null": col.NotNull, "default": col.Default,
				"identity": col.Identity, "generated": col.Generated, "constraints": inline,
			}, map[string]string{"type": col.Type, "collation": col.Collation})
			g.Use(col.ID, t.ID)
		}
		for _, k := range t.Constraints {
			add(k.ID, k.kind(), map[string]string{"def": k.Def}, nil)
			g.Use(k.ID, t.ID)
		}
	}
	for _, ix := range c.Indexes {
		add(ix.ID, model.KindIndex, map[string]any{"def": ix.Def, "valid": ix.Valid}, nil)
		g.Use(ix.ID, ix.Table)
	}
	for _, vw := range c.Views {
		add(vw.ID, model.KindView, map[string]any{"query": vw.Query, "options": vw.Options, "columns": vw.Columns},
			map[string]any{"columns": vw.Columns})
	}
	for _, f := range c.Functions {
		add(f.ID, model.KindFunction, map[string]string{"def": f.Def, "acl": f.ACL},
			map[string]string{"result": f.Result})
	}
	for _, tg := range c.Triggers {
		add(tg.ID, model.KindTrigger, map[string]string{"def": tg.Def, "enabled": tg.Enabled}, nil)
		g.Use(tg.ID, tg.Table)
	}
}

func (k *Constraint) kind() model.Kind {
	if k.Type == "f" {
		return model.KindFK
	}
	return model.KindConstraint
}
