package no.beint.pgway.checks;

import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Statement;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.TreeSet;
import no.beint.pgway.PgwayConfig;

/**
 * Canonical PostgreSQL 19+ catalog snapshot used to prove 100% semantic equivalence between
 * an original {@code V1..Vn} migration chain and its compacted {@code V1} schema.
 */
final class CatalogSnapshot {
    private final Map<String, String> objects;

    private CatalogSnapshot(Map<String, String> objects) {
        this.objects = objects;
    }

    static List<String> findNonEmptyTables(Connection conn, String historySchema) throws SQLException {
        List<String[]> tables = new ArrayList<>();
        queryInto(conn, """
            SELECT n.nspname, c.relname
            FROM pg_catalog.pg_class c
            JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
            WHERE c.relkind IN ('r', 'p')
              AND n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND n.nspname NOT LIKE 'pg_toast%'
              AND NOT (n.nspname = ? AND c.relname = ?)
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_class'::regclass
                    AND d.objid = c.oid
                    AND d.deptype = 'e'
              )
            ORDER BY n.nspname, c.relname
            """, rs -> tables.add(
                new String[] {rs.getString(1), rs.getString(2)}
            ), historySchema, PgwayConfig.HISTORY_TABLE);
        List<String> nonEmpty = new ArrayList<>();
        try (Statement stmt = conn.createStatement()) {
            for (String[] t : tables) {
                String q = "\"" + t[0].replace("\"", "\"\"") + "\".\"" + t[1].replace("\"", "\"\"") + "\"";
                try (ResultSet rs = stmt.executeQuery("SELECT EXISTS (SELECT 1 FROM " + q + " LIMIT 1)")) {
                    if (rs.next() && rs.getBoolean(1)) {
                        nonEmpty.add(t[0] + "." + t[1]);
                    }
                }
            }
        }
        return nonEmpty;
    }

    static CatalogSnapshot capture(Connection conn, String historySchema) throws SQLException {
        Map<String, String> out = new TreeMap<>();
        try (Statement stmt = conn.createStatement()) {
            String quotedSchema = "\"" + historySchema.replace("\"", "\"\"") + "\"";
            if ("public".equals(historySchema)) {
                stmt.execute("SET search_path TO public");
            } else {
                stmt.execute("SET search_path TO " + quotedSchema + ", public");
            }
        }

        // 1. Schemas
        queryInto(conn, """
            SELECT nspname
            FROM pg_catalog.pg_namespace
            WHERE nspname NOT IN ('pg_catalog', 'information_schema', 'public')
              AND nspname NOT LIKE 'pg_toast%'
              AND nspname NOT LIKE 'pg_temp_%'
            ORDER BY nspname
            """, rs -> out.put("schema:" + rs.getString(1), "EXISTS"));

        // 2. Extensions
        queryInto(conn, """
            SELECT e.extname, n.nspname
            FROM pg_catalog.pg_extension e
            JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
            WHERE e.extname <> 'plpgsql'
            ORDER BY e.extname
            """, rs -> out.put("extension:" + rs.getString(1), rs.getString(2)));

        // 3. Enums & Domains
        queryInto(conn, """
            SELECT n.nspname, t.typname, string_agg(e.enumlabel, ',' ORDER BY e.enumsortorder)
            FROM pg_catalog.pg_type t
            JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
            JOIN pg_catalog.pg_enum e ON e.enumtypid = t.oid
            WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e'
              )
            GROUP BY n.nspname, t.typname
            """, rs -> out.put("enum:" + rs.getString(1) + "." + rs.getString(2), rs.getString(3)));

        queryInto(conn, """
            SELECT n.nspname, t.typname,
                   pg_catalog.format_type(t.typbasetype, t.typtypmod),
                   t.typnotnull,
                   coalesce(t.typdefault, ''),
                   coalesce((
                       SELECT string_agg(pg_catalog.pg_get_constraintdef(c.oid, true), '; ' ORDER BY c.conname)
                       FROM pg_catalog.pg_constraint c WHERE c.contypid = t.oid
                   ), '')
            FROM pg_catalog.pg_type t
            JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
            WHERE t.typtype = 'd'
              AND n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e'
              )
            """, rs -> out.put(
                "domain:" + rs.getString(1) + "." + rs.getString(2),
                rs.getString(3) + "|notnull=" + rs.getBoolean(4) + "|def=" + rs.getString(5) + "|chk=" + rs.getString(6)
            ));

        // 4. All user sequences (standalone, column-owned, and identity-backed)
        queryInto(conn, """
            SELECT n.nspname, c.relname,
                   pg_catalog.format_type(s.seqtypid, NULL),
                   s.seqstart, s.seqincrement, s.seqmin, s.seqmax, s.seqcache, s.seqcycle,
                   coalesce((
                       SELECT tn.nspname || '.' || tc.relname || '.' || ta.attname || ':' || d.deptype::text
                       FROM pg_catalog.pg_depend d
                       JOIN pg_catalog.pg_class tc ON tc.oid = d.refobjid
                       JOIN pg_catalog.pg_namespace tn ON tn.oid = tc.relnamespace
                       JOIN pg_catalog.pg_attribute ta ON ta.attrelid = tc.oid AND ta.attnum = d.refobjsubid
                       WHERE d.classid = 'pg_catalog.pg_class'::regclass
                         AND d.objid = c.oid
                         AND d.refclassid = 'pg_catalog.pg_class'::regclass
                         AND d.deptype IN ('a', 'i')
                       LIMIT 1
                   ), '')
            FROM pg_catalog.pg_sequence s
            JOIN pg_catalog.pg_class c ON c.oid = s.seqrelid
            JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
            WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_class'::regclass
                    AND d.objid = c.oid
                    AND d.deptype = 'e'
              )
            """, rs -> out.put(
                "sequence:" + rs.getString(1) + "." + rs.getString(2),
                rs.getString(3) + "|start=" + rs.getLong(4) + "|inc=" + rs.getLong(5)
                    + "|min=" + rs.getLong(6) + "|max=" + rs.getLong(7)
                    + "|cache=" + rs.getLong(8) + "|cycle=" + rs.getBoolean(9)
                    + "|owner=" + rs.getString(10)
            ));

        // 5. Tables, reloptions, partitioning, inheritance & row-level security flags
        queryInto(conn, """
            SELECT n.nspname, c.relname, c.relkind::text, c.relpersistence::text,
                   coalesce(array_to_string(c.reloptions, ','), ''),
                   coalesce(pg_catalog.pg_get_partkeydef(c.oid), ''),
                   c.relispartition,
                   coalesce(pg_catalog.pg_get_expr(c.relpartbound, c.oid), ''),
                   coalesce(array_to_string(toast.reloptions, ','), ''),
                   c.relrowsecurity, c.relforcerowsecurity, c.relreplident::text,
                   coalesce(am.amname, ''),
                   coalesce((
                       SELECT string_agg(inh.inhparent::regclass::text, ',' ORDER BY inh.inhseqno)
                       FROM pg_catalog.pg_inherits inh WHERE inh.inhrelid = c.oid
                   ), '')
            FROM pg_catalog.pg_class c
            JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
            LEFT JOIN pg_catalog.pg_class toast ON toast.oid = c.reltoastrelid
            LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
            WHERE c.relkind IN ('r', 'p')
              AND n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND n.nspname NOT LIKE 'pg_toast%'
              AND NOT (n.nspname = ? AND c.relname = ?)
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
              )
            """, rs -> out.put(
                "table:" + rs.getString(1) + "." + rs.getString(2),
                "kind=" + rs.getString(3) + "|persist=" + rs.getString(4)
                    + "|opts=" + rs.getString(5) + "|part=" + rs.getString(6)
                    + "|ispart=" + rs.getBoolean(7) + "|bound=" + rs.getString(8)
                    + "|toast=" + rs.getString(9)
                    + "|rls=" + rs.getBoolean(10) + "|forcerls=" + rs.getBoolean(11)
                    + "|replident=" + rs.getString(12) + "|am=" + rs.getString(13)
                    + "|parents=" + rs.getString(14)
            ), historySchema, PgwayConfig.HISTORY_TABLE);

        // 6. Columns (exact order via row_number ignoring dropped cols, types, defaults, identity, generated, storage)
        queryInto(conn, """
            SELECT n.nspname, c.relname,
                   row_number() OVER (PARTITION BY c.oid ORDER BY a.attnum) AS pos,
                   a.attname,
                   pg_catalog.format_type(a.atttypid, a.atttypmod),
                   a.attnotnull,
                   a.attidentity::text,
                   a.attgenerated::text,
                   coalesce(pg_catalog.pg_get_expr(ad.adbin, ad.adrelid), ''),
                   a.attstorage::text,
                   coalesce(col.collname, ''),
                   coalesce(a.attstattarget::text, ''),
                   a.attcompression::text,
                   coalesce((
                       SELECT string_agg(opt, ',') FROM unnest(a.attoptions) opt
                       WHERE NOT starts_with(opt, 'pg_') -- PostgreSQL-internal, e.g. pg_attver
                   ), '')
            FROM pg_catalog.pg_attribute a
            JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
            JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
            LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
            LEFT JOIN pg_catalog.pg_collation col ON col.oid = a.attcollation AND a.attcollation <> 0
            WHERE c.relkind IN ('r', 'p')
              AND a.attnum > 0
              AND NOT a.attisdropped
              AND n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND n.nspname NOT LIKE 'pg_toast%'
              AND NOT (n.nspname = ? AND c.relname = ?)
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
              )
            """, rs -> {
                String key = "col:" + rs.getString(1) + "." + rs.getString(2) + "." + rs.getString(4);
                out.put(
                    key,
                    "pos=" + rs.getInt(3)
                        + "|type=" + rs.getString(5)
                        + "|notnull=" + rs.getBoolean(6)
                        + "|ident=" + rs.getString(7)
                        + "|gen=" + rs.getString(8)
                        + "|expr=" + rs.getString(9)
                        + "|storage=" + rs.getString(10)
                        + "|coll=" + rs.getString(11)
                        + "|stats=" + rs.getString(12)
                        + "|compression=" + rs.getString(13)
                        + "|opts=" + rs.getString(14)
                );
            }, historySchema, PgwayConfig.HISTORY_TABLE);

        // 7. Constraints (PK, UNIQUE, FK, CHECK, EXCLUDE — skip PG18+ NOT NULL catalog rows 'n' already checked via attnotnull)
        queryInto(conn, """
            SELECT n.nspname, c.relname, con.conname, con.contype::text,
                   pg_catalog.pg_get_constraintdef(con.oid, true)
            FROM pg_catalog.pg_constraint con
            JOIN pg_catalog.pg_class c ON c.oid = con.conrelid
            JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
            WHERE con.conrelid <> 0
              AND con.contype IN ('p', 'u', 'f', 'c', 'x')
              AND n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND n.nspname NOT LIKE 'pg_toast%'
              AND NOT (n.nspname = ? AND c.relname = ?)
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
              )
            """, rs -> out.put(
                "constraint:" + rs.getString(1) + "." + rs.getString(2) + "." + rs.getString(3),
                rs.getString(4) + ":" + rs.getString(5)
            ), historySchema, PgwayConfig.HISTORY_TABLE);

        // 8. Non-constraint indexes
        queryInto(conn, """
            SELECT n.nspname, t.relname, i.relname, pg_catalog.pg_get_indexdef(i.oid)
            FROM pg_catalog.pg_index idx
            JOIN pg_catalog.pg_class i ON i.oid = idx.indexrelid
            JOIN pg_catalog.pg_class t ON t.oid = idx.indrelid
            JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
            WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND n.nspname NOT LIKE 'pg_toast%'
              AND NOT (n.nspname = ? AND t.relname = ?)
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_constraint con
                  WHERE con.conindid = i.oid AND con.contype IN ('p', 'u', 'x')
              )
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = t.oid AND d.deptype = 'e'
              )
            """, rs -> out.put(
                "index:" + rs.getString(1) + "." + rs.getString(2) + "." + rs.getString(3),
                rs.getString(4)
            ), historySchema, PgwayConfig.HISTORY_TABLE);

        // 9. Views & Materialized views
        queryInto(conn, """
            SELECT n.nspname, c.relname, c.relkind::text, pg_catalog.pg_get_viewdef(c.oid, true),
                   coalesce(array_to_string(c.reloptions, ','), '')
            FROM pg_catalog.pg_class c
            JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
            WHERE c.relkind IN ('v', 'm')
              AND n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
              )
            """, rs -> out.put(
                "view:" + rs.getString(1) + "." + rs.getString(2),
                rs.getString(3) + ":" + rs.getString(4).strip() + "|opts=" + rs.getString(5)
            ));

        // 10. Functions & Procedures
        queryInto(conn, """
            SELECT n.nspname, p.proname, pg_catalog.pg_get_function_identity_arguments(p.oid),
                   pg_catalog.pg_get_functiondef(p.oid)
            FROM pg_catalog.pg_proc p
            JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
            WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e'
              )
            """, rs -> out.put(
                "func:" + rs.getString(1) + "." + rs.getString(2) + "(" + rs.getString(3) + ")",
                rs.getString(4).strip()
            ));

        // 11. Triggers
        queryInto(conn, """
            SELECT n.nspname, c.relname, t.tgname, pg_catalog.pg_get_triggerdef(t.oid, true), t.tgenabled::text
            FROM pg_catalog.pg_trigger t
            JOIN pg_catalog.pg_class c ON c.oid = t.tgrelid
            JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
            WHERE NOT t.tgisinternal
              AND n.nspname NOT IN ('pg_catalog', 'information_schema')
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'
              )
            """, rs -> out.put(
                "trigger:" + rs.getString(1) + "." + rs.getString(2) + "." + rs.getString(3),
                rs.getString(4) + "|enabled=" + rs.getString(5)
            ));

        // 12. Index roles set with ALTER TABLE (CLUSTER ON / REPLICA IDENTITY USING INDEX)
        queryInto(conn, """
            SELECT idx.indexrelid::regclass::text, idx.indisclustered, idx.indisreplident
            FROM pg_catalog.pg_index idx
            WHERE (idx.indisclustered OR idx.indisreplident)
              AND idx.indexrelid >= 16384
            """, rs -> out.put(
                "indexrole:" + rs.getString(1),
                "clustered=" + rs.getBoolean(2) + "|replident=" + rs.getBoolean(3)
            ));

        // 13. Comments on every kind of object
        queryInto(conn, """
            SELECT o.type, o.identity, d.description
            FROM pg_catalog.pg_description d
            CROSS JOIN LATERAL pg_catalog.pg_identify_object(d.classoid, d.objoid, d.objsubid) o
            WHERE (d.objoid >= 16384 OR d.classoid = 'pg_catalog.pg_namespace'::regclass)
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend dep
                  WHERE dep.classid = d.classoid AND dep.objid = d.objoid AND dep.deptype = 'e'
              )
            """, rs -> out.put("comment:" + rs.getString(1) + ":" + rs.getString(2), rs.getString(3)));

        // 14. Privileges that differ from the owner's defaults
        queryInto(conn, """
            SELECT o.type, o.identity, x.acl::text
            FROM (
                SELECT 'pg_catalog.pg_class'::regclass AS classid, oid AS objid, 0 AS subid, relacl AS acl,
                       acldefault(CASE relkind WHEN 'S' THEN 's'::"char" ELSE 'r'::"char" END, relowner) AS default_acl
                FROM pg_catalog.pg_class
                UNION ALL
                SELECT 'pg_catalog.pg_class'::regclass, a.attrelid, a.attnum, a.attacl, acldefault('c', c.relowner)
                FROM pg_catalog.pg_attribute a
                JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
                UNION ALL
                SELECT 'pg_catalog.pg_proc'::regclass, oid, 0, proacl, acldefault('f', proowner)
                FROM pg_catalog.pg_proc
                UNION ALL
                SELECT 'pg_catalog.pg_type'::regclass, oid, 0, typacl, acldefault('T', typowner)
                FROM pg_catalog.pg_type
                UNION ALL
                SELECT 'pg_catalog.pg_namespace'::regclass, oid, 0, nspacl, acldefault('n', nspowner)
                FROM pg_catalog.pg_namespace
            ) x
            CROSS JOIN LATERAL pg_catalog.pg_identify_object(x.classid, x.objid, x.subid) o
            WHERE x.acl IS NOT NULL
              AND x.acl::text <> x.default_acl::text
              AND (x.objid >= 16384 OR x.classid = 'pg_catalog.pg_namespace'::regclass)
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = x.classid AND d.objid = x.objid AND d.deptype = 'e'
              )
            """, rs -> out.put("privileges:" + rs.getString(1) + ":" + rs.getString(2), rs.getString(3)));

        // 15. Kinds of objects SchemaCompactor never emits. Listing them makes compaction refuse instead of dropping them.
        queryInto(conn, """
            SELECT o.type, o.identity
            FROM (
                SELECT 'pg_catalog.pg_policy'::regclass AS classid, oid AS objid FROM pg_catalog.pg_policy
                UNION ALL SELECT 'pg_catalog.pg_statistic_ext'::regclass, oid FROM pg_catalog.pg_statistic_ext
                UNION ALL SELECT 'pg_catalog.pg_rewrite'::regclass, oid FROM pg_catalog.pg_rewrite WHERE rulename <> '_RETURN'
                UNION ALL SELECT 'pg_catalog.pg_class'::regclass, oid FROM pg_catalog.pg_class WHERE relkind IN ('c', 'f', 'g')
                UNION ALL SELECT 'pg_catalog.pg_type'::regclass, oid FROM pg_catalog.pg_type
                          WHERE typtype = 'r' OR (typtype = 'b' AND typcategory <> 'A')
                UNION ALL SELECT 'pg_catalog.pg_collation'::regclass, oid FROM pg_catalog.pg_collation
                UNION ALL SELECT 'pg_catalog.pg_conversion'::regclass, oid FROM pg_catalog.pg_conversion
                UNION ALL SELECT 'pg_catalog.pg_cast'::regclass, oid FROM pg_catalog.pg_cast
                UNION ALL SELECT 'pg_catalog.pg_operator'::regclass, oid FROM pg_catalog.pg_operator
                UNION ALL SELECT 'pg_catalog.pg_opfamily'::regclass, oid FROM pg_catalog.pg_opfamily
                UNION ALL SELECT 'pg_catalog.pg_opclass'::regclass, oid FROM pg_catalog.pg_opclass
                UNION ALL SELECT 'pg_catalog.pg_am'::regclass, oid FROM pg_catalog.pg_am
                UNION ALL SELECT 'pg_catalog.pg_language'::regclass, oid FROM pg_catalog.pg_language
                UNION ALL SELECT 'pg_catalog.pg_transform'::regclass, oid FROM pg_catalog.pg_transform
                UNION ALL SELECT 'pg_catalog.pg_ts_config'::regclass, oid FROM pg_catalog.pg_ts_config
                UNION ALL SELECT 'pg_catalog.pg_ts_dict'::regclass, oid FROM pg_catalog.pg_ts_dict
                UNION ALL SELECT 'pg_catalog.pg_ts_parser'::regclass, oid FROM pg_catalog.pg_ts_parser
                UNION ALL SELECT 'pg_catalog.pg_ts_template'::regclass, oid FROM pg_catalog.pg_ts_template
                UNION ALL SELECT 'pg_catalog.pg_foreign_data_wrapper'::regclass, oid FROM pg_catalog.pg_foreign_data_wrapper
                UNION ALL SELECT 'pg_catalog.pg_foreign_server'::regclass, oid FROM pg_catalog.pg_foreign_server
                UNION ALL SELECT 'pg_catalog.pg_event_trigger'::regclass, oid FROM pg_catalog.pg_event_trigger
                UNION ALL SELECT 'pg_catalog.pg_publication'::regclass, oid FROM pg_catalog.pg_publication
                UNION ALL SELECT 'pg_catalog.pg_default_acl'::regclass, oid FROM pg_catalog.pg_default_acl
            ) x
            CROSS JOIN LATERAL pg_catalog.pg_identify_object(x.classid, x.objid, 0) o
            WHERE x.objid >= 16384
              AND NOT EXISTS (
                  SELECT 1 FROM pg_catalog.pg_depend d
                  WHERE d.classid = x.classid AND d.objid = x.objid AND d.deptype = 'e'
              )
            """, rs -> out.put(rs.getString(1) + ":" + rs.getString(2), "EXISTS"));

        return new CatalogSnapshot(out);
    }

    List<String> diff(CatalogSnapshot other) {
        List<String> diffs = new ArrayList<>();
        Set<String> allKeys = new TreeSet<>();
        allKeys.addAll(this.objects.keySet());
        allKeys.addAll(other.objects.keySet());
        for (String key : allKeys) {
            String a = this.objects.get(key);
            String b = other.objects.get(key);
            if (a == null) {
                diffs.add("EXTRA in compacted: " + key + " = " + b);
            } else if (b == null) {
                diffs.add("MISSING in compacted: " + key + " = " + a);
            } else if (!a.equals(b)) {
                diffs.add("MISMATCH " + key + "\n  expected: " + a + "\n  actual:   " + b);
            }
        }
        return diffs;
    }

    @FunctionalInterface
    private interface RowConsumer {
        void accept(ResultSet rs) throws SQLException;
    }

    private static void queryInto(Connection conn, String sql, RowConsumer consumer, String... params)
            throws SQLException {
        try (PreparedStatement ps = conn.prepareStatement(sql)) {
            for (int i = 0; i < params.length; i++) {
                ps.setString(i + 1, params[i]);
            }
            try (ResultSet rs = ps.executeQuery()) {
                while (rs.next()) {
                    consumer.accept(rs);
                }
            }
        }
    }
}
