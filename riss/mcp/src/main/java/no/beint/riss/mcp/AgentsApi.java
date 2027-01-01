package no.beint.riss.mcp;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.Comparator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Optional;
import java.util.regex.Pattern;

/** Read-only discovery over one trusted, compiled AgentsAPI catalog. No HTTP or execution privileges. */
public final class AgentsApi {
    private static final Pattern WHITESPACE = Pattern.compile("\\s+");
    private static final List<String> SCOPED_COLUMNS = List.of("id", "method", "path", "title", "effects", "scopes");
    private static final List<String> UNSCOPED_COLUMNS = List.of("id", "method", "path", "title", "effects");
    static int staticSegments(String path) {
        int count = 0;
        for (var segment : path.split("/")) {
            if (!segment.isEmpty() && !(segment.startsWith("{") && segment.endsWith("}"))) count++;
        }
        return count;
    }

    private record Entry(String id, String method, String path, int depth, String resource, String summary, String secondary,
                         List<String> topics, List<String> scopes, List<Object> row) {
        boolean matches(String topic, String scope) {
            return (scope.isEmpty() || scope.equals("all") || scopes.contains(scope))
                    && (topic.isEmpty() || topics.contains(topic));
        }

        int score(List<String> tokens, boolean route) {
            // An explicit verb and path identify one route. In prose, "post" may name the resource.
            if (route) {
                if (!method.equalsIgnoreCase(tokens.getFirst())) return -1;
                var prefix = tokens.getLast();
                if (path.equalsIgnoreCase(prefix)) return 1;
                return path.regionMatches(true, 0, prefix, 0, prefix.length()) ? 0 : -1;
            }
            int score = 0;
            for (var token : tokens) {
                if (id.equalsIgnoreCase(token)) score += 10;
                else if (resource.contains(token)) score += 4;
                else if (summary.contains(token)) score += 3;
                else if (secondary.contains(token) || method.equalsIgnoreCase(token)) score++;
                else return -1;
            }
            return score;
        }
    }

    private final Map<String, byte[]> operations = new LinkedHashMap<>();
    private final Map<String, byte[]> schemas = new LinkedHashMap<>();
    private final byte[] topicBytes;
    private final Map<String, Object> topics;
    private final List<Entry> index = new ArrayList<>();
    private final byte[] overview;
    private final boolean scoped;

    /** basePath is the mount point of the discovery endpoints, for example /agentsapi. */
    public AgentsApi(byte[] catalog, String basePath) {
        this(catalog, basePath, null);
    }

    /** Optional mcpPath advertises an MCP endpoint link on the overview document, for example /mcp. */
    public AgentsApi(byte[] catalog, String basePath, String mcpPath) {
        var document = Json.object(Json.parse(catalog));
        checkVersion(document);
        var cards = Json.object(document.remove("operations"));
        Json.object(document.remove("schemas")).forEach((name, value) -> schemas.put(name, Json.bytes(value)));
        topics = Json.object(document.remove("topics"));
        topicBytes = Json.bytes(topics);
        var groups = new TopicIndex();
        scoped = cards.values().stream().anyMatch(raw -> Json.object(raw).containsKey("scopes"));
        cards.forEach((id, raw) -> {
            var card = Json.object(raw);
            card.put("id", id);
            operations.put(id, Json.bytes(card));
            var method = Json.string(card.get("method"));
            var path = Json.string(card.get("path"));
            var title = card.getOrDefault("title", "");
            var names = Json.list(card.getOrDefault("topics", List.of())).stream().map(Json::string).toList();
            var scopes = Json.list(card.getOrDefault("scopes", List.of())).stream().map(Json::string).toList();
            groups.add(scopes, names);
            var resource = String.join(" ", path, String.join(" ", names), card.getOrDefault("keywords", "").toString());
            var summary = String.join(" ", id, title.toString());
            var effects = card.getOrDefault("effects", List.of());
            List<Object> row = scoped ? List.of(id, method, path, title, effects, scopes) : List.of(id, method, path, title, effects);
            index.add(new Entry(id, method, path, staticSegments(path), resource.toLowerCase(Locale.ROOT),
                    summary.toLowerCase(Locale.ROOT), card.getOrDefault("description", "").toString().toLowerCase(Locale.ROOT),
                    names, scopes, row));
        });
        index.sort(Comparator.comparing(Entry::id));
        document.put("operations", operations.size());
        document.put("topics", groups.grouped());
        if (mcpPath != null && !mcpPath.isBlank()) document.put("mcp", mcpPath);
        document.put("get", Json.map("topics", basePath + "/topics",
                "search", basePath + "/search?q={words}&topic={topic}&scope={scope}&offset={offset}",
                "operation", basePath + "/operations/{id}", "schema", basePath + "/schemas/{name}"));
        document.put("guide", "Optional filters: q for words, topic and scope for exact names. Start at offset 0. "
                + "Global means no named context. Authentication still applies. Read the operation before calling. "
                + "Headers and sharedResponses refer to this index. Follow #/schemas/{name} via schema. "
                + "Missing or empty guidance means unknown. Never infer safe retries.");
        overview = Json.bytes(document);
    }

    static void checkVersion(Map<String, Object> document) {
        if (!java.math.BigDecimal.ONE.equals(document.get("agentsapi")))
            throw new IllegalArgumentException("Expected AgentsAPI version 1");
    }

    public byte[] overview() { return overview.clone(); }
    public byte[] topics() { return topicBytes.clone(); }

    public Optional<byte[]> operation(String id) {
        return Optional.ofNullable(operations.get(id)).map(byte[]::clone);
    }

    public Optional<byte[]> schema(String name) {
        return Optional.ofNullable(schemas.get(name)).map(byte[]::clone);
    }

    public byte[] search(String query, int offset) {
        return search(query, offset, "", "");
    }

    public byte[] search(String query, int offset, String topic, String scope) {
        if (query.length() > 256 || offset < 0) throw new IllegalArgumentException("Invalid search");
        var tokens = query.isEmpty() ? List.<String>of()
                : Arrays.stream(WHITESPACE.split(query.toLowerCase(Locale.ROOT))).filter(s -> !s.isEmpty()).distinct().toList();
        var rows = new ArrayList<List<Object>>(15);
        int total = 0;
        if (tokens.isEmpty()) {
            // Browse in ID order without allocating or sorting a result for every operation.
            for (var entry : index) {
                if (!entry.matches(topic, scope)) continue;
                if (total++ >= offset && rows.size() < 15) rows.add(entry.row);
            }
        } else {
            record Match(Entry entry, int score) {}
            boolean route = tokens.size() == 2 && tokens.getLast().startsWith("/") &&
                    switch (tokens.getFirst()) {
                        case "get", "post", "put", "patch", "delete", "head", "options", "trace" -> true;
                        default -> false;
                    };
            var matches = new ArrayList<Match>();
            for (var entry : index) {
                if (!entry.matches(topic, scope)) continue;
                int score = entry.score(tokens, route);
                if (score >= 0) matches.add(new Match(entry, score));
            }
            // Prefer higher score, then shallower resource paths, then alphabetical ID order (stable sort).
            matches.sort(Comparator.comparingInt(Match::score).reversed().thenComparingInt(m -> m.entry.depth));
            total = matches.size();
            for (int i = offset; i < total && rows.size() < 15; i++) rows.add(matches.get(i).entry.row);
        }
        var columns = scoped ? SCOPED_COLUMNS : UNSCOPED_COLUMNS;
        var result = Json.map("total", total, "columns", columns, "rows", rows);
        if (total > 0 && topics.get(topic) instanceof String description && !description.isBlank())
            result.put("topicDescription", description);
        if (offset + rows.size() < total) result.put("nextOffset", offset + rows.size());
        return Json.bytes(result);
    }
}
