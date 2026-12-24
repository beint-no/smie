package no.beint.vev.compiler;

import java.sql.Connection;
import java.sql.SQLException;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Set;

/**
 * Checks tenant restrictions on relation scans and mutations visible in PostgreSQL's generic plan.
 *
 * <p>Every scan of a relation with a {@code tenant_id} column must carry a top-level
 * {@code alias.tenant_id = $n} condition, where {@code $n} is a {@code :tenantId} bind, or
 * equal the {@code tenant_id} of another scan already proven that way. For mutations on tables
 * with {@code tenant_id}, {@code INSERT} must assign {@code :tenantId} (or a proven scan's
 * {@code tenant_id}), {@code ON CONFLICT DO UPDATE}/{@code DO SELECT} must arbitrate on a
 * tenant-keyed index or filter {@code tenant_id = :tenantId}, and {@code UPDATE}/{@code MERGE} must not reassign
 * {@code tenant_id}. Relations without {@code tenant_id}, triggers and opaque function bodies
 * remain outside this check.
 */
final class TenantScans {
    private TenantScans() {}

    record Scan(String relation, String alias, List<String> conjuncts) {}
    record Analysis(boolean writes, Set<TableUsage.Relation> relations) {}

    /** Preloaded catalog snapshot for in-process tenant scan checks across a compile run. */
    record Catalog(Set<TableUsage.Relation> tenantRelations, Set<String> quotedKeywords) {
        private static final String QUERY = """
                SELECT n.nspname, c.relname
                FROM pg_attribute a
                JOIN pg_class c ON c.oid = a.attrelid
                JOIN pg_namespace n ON n.oid = c.relnamespace
                WHERE a.attname = 'tenant_id' AND a.attnum > 0 AND NOT a.attisdropped
                UNION ALL
                SELECT NULL, word FROM pg_get_keywords() WHERE catcode <> 'U'
                """;

        static Catalog load(Connection connection) throws SQLException {
            Set<TableUsage.Relation> tenantRelations = new HashSet<>();
            Set<String> quotedKeywords = new HashSet<>();
            try (var statement = connection.createStatement(); var rows = statement.executeQuery(QUERY)) {
                while (rows.next()) {
                    String schema = rows.getString(1);
                    String name = rows.getString(2);
                    if (schema != null) tenantRelations.add(new TableUsage.Relation(schema, name));
                    else quotedKeywords.add(name);
                }
            }
            return new Catalog(Set.copyOf(tenantRelations), Set.copyOf(quotedKeywords));
        }

        boolean hasTenantColumn(String schema, String relationName) {
            return tenantRelations.contains(new TableUsage.Relation(schema, relationName));
        }
    }

    private static final String MODIFIES = """
            SELECT quote_ident(n->>'Schema') || '.' || quote_ident(n->>'Relation Name'),
                   quote_ident(n->>'Alias'),
                   n->>'Operation',
                   n->>'Conflict Resolution',
                   n->>'Conflict Filter',
                   COALESCE(n->'Conflict Arbiter Indexes', '[]'::jsonb)::text,
                   (SELECT p->'Output'->>(a.attnum - 1)
                    FROM jsonb_array_elements(COALESCE(n->'Plans', '[]'::jsonb)) p
                    WHERE p->>'Parent Relationship' = 'Outer'
                    LIMIT 1),
                   (SELECT bool_and(EXISTS (
                       SELECT 1
                       FROM pg_class ic
                       JOIN pg_namespace ins ON ins.oid = ic.relnamespace
                       JOIN pg_index ix ON ix.indexrelid = ic.oid
                       WHERE ins.nspname = n->>'Schema'
                         AND ic.relname = idx
                         AND a.attnum = ANY((ix.indkey::smallint[])[0:ix.indnkeyatts - 1])
                    ))
                    FROM jsonb_array_elements_text(COALESCE(n->'Conflict Arbiter Indexes', '[]'::jsonb)) idx)
            FROM jsonb_path_query(?::jsonb, 'strict $.**') n
            JOIN pg_attribute a
              ON a.attrelid = to_regclass(quote_ident(n->>'Schema') || '.' || quote_ident(n->>'Relation Name'))
             AND a.attname = 'tenant_id' AND a.attnum > 0 AND NOT a.attisdropped
            WHERE jsonb_typeof(n) = 'object'
              AND n->>'Node Type' = 'ModifyTable'
              AND n->>'Relation Name' IS NOT NULL
            """;

    /**
     * Proves tenant scan/mutation restrictions for tenant queries, classifies whether the query
     * writes or acquires row/advisory locks (requiring a {@code WriteScope} / {@code TenantWriteScope}),
     * and collects every relation referenced in PostgreSQL's plan.
     */
    static Analysis analyze(Connection connection, SqlSource source, Catalog catalog) throws SQLException {
        boolean writes = source.cardinality().equals("exec")
                || source.cardinality().equals("void")
                || source.forceWrite()
                || source.hasMutatingOrLockingSyntax();
        String plan;
        // The simple protocol leaves $n to EXPLAIN; the extended protocol would expect bound values.
        try (var statement = connection.createStatement().unwrap(org.postgresql.core.BaseStatement.class)) {
            statement.executeWithFlags("EXPLAIN (GENERIC_PLAN, VERBOSE, COSTS OFF, FORMAT JSON) " + source.positionalSql(),
                    org.postgresql.core.QueryExecutor.QUERY_EXECUTE_AS_SIMPLE);
            try (var result = statement.getResultSet()) {
                result.next();
                plan = result.getString(1);
            }
        }
        PlanScan planScan = scanPlanJson(plan);
        Set<TableUsage.Relation> relations = planScan.relations;
        if (!writes && planScan.hasWriteOrLock) writes = true;
        if (source.tenant() == null) return new Analysis(writes, Set.copyOf(relations));
        List<Scan> scans = new ArrayList<>();
        for (RawScan raw : planScan.rawScans) {
            if (!catalog.hasTenantColumn(raw.schema, raw.relationName)) continue;
            List<String> conjuncts = new ArrayList<>();
            if (raw.indexCond != null) conjuncts(raw.indexCond, conjuncts);
            if (raw.recheckCond != null) conjuncts(raw.recheckCond, conjuncts);
            if (raw.filter != null) conjuncts(raw.filter, conjuncts);
            String qualified = quoteIdent(raw.schema, catalog.quotedKeywords) + "."
                    + quoteIdent(raw.relationName, catalog.quotedKeywords);
            scans.add(new Scan(qualified, quoteIdent(raw.alias, catalog.quotedKeywords), conjuncts));
        }
        Set<String> tenant = new HashSet<>();
        for (int i = 0; i < source.parameters().size(); i++) {
            if (source.parameters().get(i).equals(source.tenant())) tenant.add("$" + (i + 1));
        }
        Set<String> restricted = restrictedAliases(scans, tenant);
        List<Scan> unrestricted = scans.stream().filter(scan -> !restricted.contains(scan.alias)).toList();
        if (!unrestricted.isEmpty()) {
            throw SqlSource.error(source.path(), "Tenant query reads "
                    + String.join(", ", unrestricted.stream().map(scan -> scan.relation + " as " + scan.alias).toList())
                    + " without proving rows belong to :tenantId. PostgreSQL's plan must show alias.tenant_id = :tenantId"
                    + " on each scan; join on tenant keys, compare with :tenantId directly where a materialized CTE,"
                    + " LATERAL or subquery boundary hides it, or declare -- vev.scope: global for cross-tenant SQL");
        }
        if (planScan.hasModifyTable) {
            try (var statement = connection.prepareStatement(MODIFIES)) {
                statement.setString(1, plan);
                try (var result = statement.executeQuery()) {
                    while (result.next()) {
                        String relation = result.getString(1);
                        String alias = result.getString(2);
                        String operation = result.getString(3);
                        String conflictResolution = result.getString(4);
                        String conflictFilter = result.getString(5);
                        String arbiters = result.getString(6);
                        String insertedExpr = result.getString(7);
                        Boolean arbitersIncludeTenant = result.getObject(8, Boolean.class);
                        if ("Insert".equals(operation)) {
                            if (insertedExpr == null || !isTenantValue(insertedExpr, tenant, restricted)) {
                                throw SqlSource.error(source.path(), "Tenant INSERT into " + relation
                                        + " must assign :tenantId (or a proven scan's tenant_id) to tenant_id; found "
                                        + insertedExpr + ". Use SELECT :tenantId, ... or -- vev.scope: global");
                            }
                        }
                        // DO SELECT [FOR ...] returns the existing row, so it needs the same proof as DO UPDATE.
                        if (conflictResolution != null && !conflictResolution.equals("NOTHING")) {
                            boolean safeArbiter = arbiters != null && !arbiters.equals("[]") && Boolean.TRUE.equals(arbitersIncludeTenant);
                            boolean safeFilter = false;
                            if (conflictFilter != null) {
                                List<String> filterConjuncts = new ArrayList<>();
                                conjuncts(conflictFilter, filterConjuncts);
                                safeFilter = hasTenantEquality(alias + ".tenant_id", filterConjuncts, tenant, restricted);
                            }
                            if (!safeArbiter && !safeFilter) {
                                throw SqlSource.error(source.path(), "Tenant ON CONFLICT DO " + conflictResolution + " on " + relation
                                        + " must use a conflict index containing tenant_id or filter "
                                        + alias + ".tenant_id = :tenantId");
                            }
                        }
                        if (("Update".equals(operation) || "Merge".equals(operation) || "UPDATE".equals(conflictResolution))
                                && reassignsTenantId(source.tokens())) {
                            throw SqlSource.error(source.path(), "Tenant mutation on " + relation
                                    + " must not reassign tenant_id; use -- vev.scope: global for cross-tenant changes");
                        }
                    }
                }
            }
        }
        return new Analysis(writes, Set.copyOf(relations));
    }

    /**
     * Scans not proven to belong to the bound tenant. EXPLAIN names every relation in a plan
     * uniquely, so an outer reference such as {@code v.tenant_id} identifies exactly one scan.
     */
    static List<Scan> unrestricted(List<Scan> scans, Set<String> tenantValues) {
        Set<String> restricted = restrictedAliases(scans, tenantValues);
        return scans.stream().filter(scan -> !restricted.contains(scan.alias)).toList();
    }

    private static Set<String> restrictedAliases(List<Scan> scans, Set<String> tenantValues) {
        Set<String> restricted = new HashSet<>();
        boolean changed = true;
        while (changed) {
            changed = false;
            for (Scan scan : scans) {
                if (restricted.contains(scan.alias)) continue;
                if (hasTenantEquality(scan.alias + ".tenant_id", scan.conjuncts, tenantValues, restricted)) {
                    restricted.add(scan.alias);
                    changed = true;
                }
            }
        }
        return restricted;
    }

    private static boolean hasTenantEquality(String column, List<String> conjuncts, Set<String> tenantValues, Set<String> restricted) {
        for (String conjunct : conjuncts) {
            String[] sides = equality(conjunct);
            if (sides == null) continue;
            String other = sides[0].equals(column) ? sides[1] : sides[1].equals(column) ? sides[0] : null;
            if (other != null && isTenantValue(other, tenantValues, restricted)) return true;
        }
        return false;
    }

    private static boolean isTenantValue(String expression, Set<String> tenantValues, Set<String> restricted) {
        String value = stripIntCast(unwrap(expression));
        return tenantValues.contains(value)
                || value.endsWith(".tenant_id")
                && restricted.contains(value.substring(0, value.length() - ".tenant_id".length()));
    }

    private static String stripIntCast(String value) {
        if (value.endsWith("::integer")) return unwrap(value.substring(0, value.length() - "::integer".length()));
        if (value.endsWith("::int4")) return unwrap(value.substring(0, value.length() - "::int4".length()));
        return value;
    }

    private static final Set<String> SET_END = Set.of("WHERE", "FROM", "RETURNING");

    /** Detects a SET clause targeting tenant_id (either {@code SET tenant_id =} or {@code SET (..., tenant_id) =}). */
    static boolean reassignsTenantId(List<String> tokens) {
        for (int i = 0; i < tokens.size(); i++) {
            if (tokens.get(i).equals("SET") && targetsTenantId(tokens, i)) return true;
        }
        return false;
    }

    private static boolean targetsTenantId(List<String> tokens, int set) {
        int depth = 0;
        for (int i = set; i + 2 < tokens.size(); i++) {
            String token = tokens.get(i);
            if (token.equals("(")) depth++;
            else if (token.equals(")") && --depth < 0) return false;
            if (depth > 0) continue;
            if (SET_END.contains(token) && !(token.equals("FROM") && tokens.get(i - 1).equals("DISTINCT"))) return false;
            // A target can only follow SET or a top-level comma; assigned expressions may contain CASE ... WHEN.
            if (i != set && !token.equals(",")) continue;
            if (tokens.get(i + 1).equals("TENANT_ID") && tokens.get(i + 2).equals("=")) return true;
            if (tokens.get(i + 1).equals("(") && listItems(tokens, i + 1).contains(List.of("TENANT_ID"))) return true;
        }
        return false;
    }

    /** Comma-separated items of the parenthesized list opening at {@code open}. */
    private static List<List<String>> listItems(List<String> tokens, int open) {
        List<List<String>> items = new ArrayList<>();
        int depth = 0;
        int start = open + 1;
        for (int i = open; i < tokens.size(); i++) {
            String token = tokens.get(i);
            if (token.equals("(") || token.equals("[")) depth++;
            else if (token.equals(")") || token.equals("]")) depth--;
            if (depth == 0 || depth == 1 && token.equals(",")) {
                items.add(tokens.subList(start, i));
                start = i + 1;
            }
            if (depth == 0) break;
        }
        return items;
    }

    /** Top-level AND operands of a deparsed qualifier; OR, NOT and nested expressions stay whole. */
    static void conjuncts(String expression, List<String> out) {
        String e = unwrap(expression);
        List<String> parts = split(e, " AND ");
        if (parts.size() == 1) out.add(e);
        else for (String part : parts) conjuncts(part, out);
    }

    /** The two operands of a top-level {@code =}, or null. */
    static String[] equality(String conjunct) {
        List<String> sides = split(conjunct, " = ");
        return sides.size() == 2 ? new String[] {unwrap(sides.get(0)), unwrap(sides.get(1))} : null;
    }

    private static String unwrap(String expression) {
        String e = expression.strip();
        while (e.startsWith("(") && close(e, 0) == e.length() - 1) e = e.substring(1, e.length() - 1).strip();
        return e;
    }

    /** Index of the parenthesis closing the one at {@code open}, skipping quoted text. */
    private static int close(String e, int open) {
        int depth = 0;
        for (int i = open; i < e.length(); i++) {
            char c = e.charAt(i);
            if (c == '\'' || c == '"') { i = endQuote(e, i); continue; }
            if (c == '(') depth++;
            else if (c == ')' && --depth == 0) return i;
        }
        return -1;
    }

    private static List<String> split(String e, String separator) {
        List<String> parts = new ArrayList<>();
        int depth = 0;
        int start = 0;
        for (int i = 0; i < e.length(); i++) {
            char c = e.charAt(i);
            if (c == '\'' || c == '"') { i = endQuote(e, i); continue; }
            if (c == '(' || c == '[') depth++;
            else if (c == ')' || c == ']') depth--;
            else if (depth == 0 && e.startsWith(separator, i)) {
                parts.add(e.substring(start, i));
                start = i + separator.length();
                i = start - 1;
            }
        }
        parts.add(e.substring(start));
        return parts;
    }

    private static int endQuote(String e, int open) {
        char quote = e.charAt(open);
        boolean escaped = quote == '\'' && open > 0 && (e.charAt(open - 1) == 'E' || e.charAt(open - 1) == 'e')
                && (open < 2 || !Character.isJavaIdentifierPart(e.charAt(open - 2)));
        for (int i = open + 1; i < e.length(); i++) {
            if (escaped && e.charAt(i) == '\\') { i++; continue; }
            if (e.charAt(i) == quote) {
                if (i + 1 < e.length() && e.charAt(i + 1) == quote) { i++; continue; }
                return i;
            }
        }
        return e.length() - 1;
    }

    /** Exact PostgreSQL {@code quote_ident()} parity using {@code pg_get_keywords()}. */
    static String quoteIdent(String ident, Set<String> quotedKeywords) {
        if (ident == null) return null;
        boolean safe = !ident.isEmpty() && isIdentStart(ident.charAt(0));
        int quotes = 0;
        for (int i = 0; i < ident.length(); i++) {
            char c = ident.charAt(i);
            if (!((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_')) {
                safe = false;
                if (c == '"') quotes++;
            }
        }
        if (safe && !quotedKeywords.contains(ident)) return ident;
        var out = new StringBuilder(ident.length() + 2 + quotes);
        out.append('"');
        for (int i = 0; i < ident.length(); i++) {
            char c = ident.charAt(i);
            if (c == '"') out.append("\"\"");
            else out.append(c);
        }
        return out.append('"').toString();
    }

    private static boolean isIdentStart(char c) {
        return (c >= 'a' && c <= 'z') || c == '_';
    }

    record RawScan(String schema, String relationName, String alias,
                   String indexCond, String recheckCond, String filter) {}

    record PlanScan(Set<TableUsage.Relation> relations, boolean hasWriteOrLock,
                    List<RawScan> rawScans, boolean hasModifyTable) {}

    /**
     * Scans PostgreSQL's {@code EXPLAIN (FORMAT JSON)} document in-process to collect every
     * {@code (Schema, Relation Name)} pair, extract non-ModifyTable scan predicates, and detect
     * {@code ModifyTable}/{@code LockRows} nodes without extra database roundtrips.
     */
    static PlanScan scanPlanJson(String json) {
        var scanner = new JsonPlanScanner(json);
        scanner.scanValue();
        return new PlanScan(scanner.relations, scanner.hasWriteOrLock,
                scanner.rawScans, scanner.hasModifyTable);
    }

    private static final class JsonPlanScanner {
        private final String json;
        private int pos;
        final Set<TableUsage.Relation> relations = new java.util.TreeSet<>();
        final List<RawScan> rawScans = new ArrayList<>();
        boolean hasWriteOrLock;
        boolean hasModifyTable;

        JsonPlanScanner(String json) { this.json = json; }

        void skipWhitespace() {
            while (pos < json.length() && Character.isWhitespace(json.charAt(pos))) pos++;
        }

        Object scanValue() {
            skipWhitespace();
            if (pos >= json.length()) return null;
            char c = json.charAt(pos);
            if (c == '{') { scanObject(); return null; }
            if (c == '[') { scanArray(); return null; }
            if (c == '"') return readString();
            // Number, boolean, or null literal.
            while (pos < json.length()) {
                char ch = json.charAt(pos);
                if (ch == ',' || ch == '}' || ch == ']' || Character.isWhitespace(ch)) break;
                pos++;
            }
            return null;
        }

        private void scanObject() {
            pos++; // '{'
            int scanInsertPos = rawScans.size();
            String schema = null;
            String relationName = null;
            String nodeType = null;
            String alias = null;
            String indexCond = null;
            String recheckCond = null;
            String filter = null;
            skipWhitespace();
            if (pos < json.length() && json.charAt(pos) == '}') { pos++; return; }
            while (pos < json.length()) {
                skipWhitespace();
                if (pos >= json.length() || json.charAt(pos) != '"') break;
                String key = readString();
                skipWhitespace();
                if (pos < json.length() && json.charAt(pos) == ':') pos++;
                Object value = scanValue();
                if (value instanceof String str) {
                    switch (key) {
                        case "Schema" -> schema = str;
                        case "Relation Name" -> relationName = str;
                        case "Node Type" -> nodeType = str;
                        case "Alias" -> alias = str;
                        case "Index Cond" -> indexCond = str;
                        case "Recheck Cond" -> recheckCond = str;
                        case "Filter" -> filter = str;
                        default -> {}
                    }
                }
                skipWhitespace();
                if (pos < json.length() && json.charAt(pos) == ',') { pos++; continue; }
                if (pos < json.length() && json.charAt(pos) == '}') { pos++; break; }
                break;
            }
            if (schema != null && relationName != null) {
                relations.add(new TableUsage.Relation(schema, relationName));
            }
            if (relationName != null && nodeType != null) {
                if ("ModifyTable".equals(nodeType)) {
                    hasModifyTable = true;
                } else if (schema != null) {
                    rawScans.add(scanInsertPos, new RawScan(schema, relationName, alias, indexCond, recheckCond, filter));
                }
            }
            if ("ModifyTable".equals(nodeType) || "LockRows".equals(nodeType)) {
                hasWriteOrLock = true;
            }
        }

        private void scanArray() {
            pos++; // '['
            skipWhitespace();
            if (pos < json.length() && json.charAt(pos) == ']') { pos++; return; }
            while (pos < json.length()) {
                scanValue();
                skipWhitespace();
                if (pos < json.length() && json.charAt(pos) == ',') { pos++; continue; }
                if (pos < json.length() && json.charAt(pos) == ']') { pos++; break; }
                break;
            }
        }

        private String readString() {
            pos++; // opening '"'
            int start = pos;
            while (pos < json.length()) {
                char c = json.charAt(pos++);
                if (c == '"') return json.substring(start, pos - 1);
                if (c == '\\') {
                    // Slow path with escape handling.
                    var out = new StringBuilder(json.substring(start, pos - 1));
                    pos--;
                    while (pos < json.length()) {
                        char ch = json.charAt(pos++);
                        if (ch == '"') return out.toString();
                        if (ch == '\\' && pos < json.length()) {
                            char esc = json.charAt(pos++);
                            switch (esc) {
                                case '"', '\\', '/' -> out.append(esc);
                                case 'b' -> out.append('\b');
                                case 'f' -> out.append('\f');
                                case 'n' -> out.append('\n');
                                case 'r' -> out.append('\r');
                                case 't' -> out.append('\t');
                                case 'u' -> {
                                    if (pos + 4 <= json.length()) {
                                        out.append((char) Integer.parseInt(json.substring(pos, pos + 4), 16));
                                        pos += 4;
                                    }
                                }
                                default -> out.append(esc);
                            }
                        } else {
                            out.append(ch);
                        }
                    }
                    return out.toString();
                }
            }
            return json.substring(start);
        }
    }
}
