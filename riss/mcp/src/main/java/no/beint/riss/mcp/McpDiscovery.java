package no.beint.riss.mcp;

import java.math.BigDecimal;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.TreeMap;
import java.util.regex.Pattern;

/** Compact progressive-disclosure tool surface backed by a compiled catalog. */
final class McpDiscovery {
    static final String SEARCH_TOOL = "search_operations";
    static final String DESCRIBE_TOOL = "describe_operation";
    static final String CALL_TOOL = "call_operation";

    private static final Pattern WHITESPACE = Pattern.compile("\\s+");

    private static final int DEFAULT_LIMIT = 25;
    private static final int MAX_LIMIT = 100;
    private static final int MAX_DESCRIBE = 10;
    private static final BigDecimal MAX_INT = BigDecimal.valueOf(Integer.MAX_VALUE);

    private static final Map<String, Object> SEARCH_SCHEMA = Json.map(
            "type", "object",
            "properties", Json.map(
                    "query", Json.map("type", "string", "description", "Case-insensitive keywords matched against operation name, title, description, path, and tags."),
                    "scope", Json.map("type", "string", "description", "Exact context from the topic index, e.g. tenant or global."),
                    "tag", Json.map("type", "string", "description", "Filter by API tag name (case-insensitive substring or exact match)."),
                    "method", Json.map("type", "string", "enum", List.of("GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"), "description", "Filter by HTTP method."),
                    "path", Json.map("type", "string", "description", "Filter by API path substring (case-insensitive)."),
                    "limit", Json.map("type", "integer", "minimum", 1, "maximum", MAX_LIMIT, "description", "Maximum number of operations to return (default 25, max 100)."),
                    "offset", Json.map("type", "integer", "minimum", 0, "description", "Pagination offset (default 0).")),
            "additionalProperties", false);

    private static final Map<String, Object> DESCRIBE_SCHEMA = Json.map(
            "type", "object",
            "properties", Json.map(
                    "operation", Json.map("type", "string", "minLength", 1, "description", "Single exact operation name from search_operations."),
                    "operations", Json.map("type", "array", "items", Json.map("type", "string", "minLength", 1), "minItems", 1, "maxItems", MAX_DESCRIBE, "description", "List of 1 to 10 exact operation names from search_operations.")),
            "additionalProperties", false);

    private static final Map<String, Object> CALL_SCHEMA = Json.map(
            "type", "object",
            "properties", Json.map(
                    "operation", Json.map("type", "string", "minLength", 1, "description", "Exact operation name to call (from search_operations or instructions)."),
                    "arguments", Json.map("type", "object", "description", "Structured arguments (path, query, headers, body) matching describe_operation's inputSchema.")),
            "required", List.of("operation"),
            "additionalProperties", false);

    private static final List<Object> TOOL_DEFINITIONS = List.of(
            Json.map("name", SEARCH_TOOL,
                    "title", "Search API operations",
                    "description", "Search operations by keyword, scope, tag, HTTP method or path. Call without filters to browse topics. Use describe_operation before calling an unfamiliar operation.",
                    "inputSchema", SEARCH_SCHEMA,
                    "annotations", Json.map("readOnlyHint", true, "destructiveHint", false, "idempotentHint", true, "openWorldHint", false)),
            Json.map("name", DESCRIBE_TOOL,
                    "title", "Describe API operation",
                    "description", "Return full documentation, inputSchema, and outputSchema for 1 to 10 operations by exact operation name from search_operations.",
                    "inputSchema", DESCRIBE_SCHEMA,
                    "annotations", Json.map("readOnlyHint", true, "destructiveHint", false, "idempotentHint", true, "openWorldHint", false)),
            Json.map("name", CALL_TOOL,
                    "title", "Call API operation",
                    "description", "Execute an API operation by exact name with structured arguments (path, query, headers, body) matching describe_operation's inputSchema.",
                    "inputSchema", CALL_SCHEMA,
                    "annotations", Json.map("openWorldHint", false)));

    record CallTarget(String operation, Map<String, Object> arguments) {}

    private record Entry(CompiledTool tool, int depth, String nameLower, String titleLower, String pathLower,
                         List<String> tagLowers, String tagsLower, String descLower) {
        boolean matchesTag(String tagLower) {
            for (var tag : tagLowers) {
                if (tag.contains(tagLower)) return true;
            }
            return false;
        }

        boolean matchesTagExact(String tagLower) {
            for (var tag : tagLowers) {
                if (tag.equals(tagLower)) return true;
            }
            return false;
        }
    }

    private final Map<String, CompiledTool> tools;
    private final List<Entry> index;
    private final List<Map<String, Object>> tagSummary;
    private final Map<String, List<String>> topics;
    private final Map<String, String> tagDescriptions = new TreeMap<>(String.CASE_INSENSITIVE_ORDER);

    McpDiscovery(Map<String, CompiledTool> tools, Object rawCatalogTags) {
        this.tools = tools;
        var entries = new ArrayList<Entry>(tools.size());
        var groups = new TopicIndex();
        var tagCounts = new TreeMap<String, Integer>(String.CASE_INSENSITIVE_ORDER);
        for (var tool : tools.values()) {
            groups.add(tool.scopes, tool.tags);
            var tagLowers = tool.tags.stream().map(t -> t.toLowerCase(Locale.ROOT)).toList();
            entries.add(new Entry(
                    tool,
                    AgentsApi.staticSegments(tool.path),
                    tool.name.toLowerCase(Locale.ROOT),
                    tool.title.toLowerCase(Locale.ROOT),
                    tool.path.toLowerCase(Locale.ROOT),
                    tagLowers,
                    String.join(" ", tagLowers),
                    (tool.description + " " + tool.guidance.getOrDefault("keywords", "")).toLowerCase(Locale.ROOT)));
            for (var tag : tool.tags) tagCounts.merge(tag, 1, Integer::sum);
        }
        this.index = List.copyOf(entries);

        this.topics = groups.grouped();
        if (rawCatalogTags instanceof List<?> list) {
            for (var item : list) {
                if (!(item instanceof Map<?, ?>)) continue;
                var map = Json.object(item);
                if (map.get("name") instanceof String name && map.get("description") instanceof String desc && !desc.isBlank()) {
                    tagDescriptions.put(name, desc);
                }
            }
        }
        var summary = new ArrayList<Map<String, Object>>(tagCounts.size());
        tagCounts.entrySet().stream()
                .sorted(Comparator.<Map.Entry<String, Integer>>comparingInt(Map.Entry::getValue).reversed()
                        .thenComparing(Map.Entry::getKey, String.CASE_INSENSITIVE_ORDER))
                .forEach(entry -> {
                    var item = Json.map("name", entry.getKey(), "count", entry.getValue());
                    var desc = tagDescriptions.get(entry.getKey());
                    if (desc != null) item.put("description", desc);
                    summary.add(item);
                });
        this.tagSummary = List.copyOf(summary);
    }

    static List<Object> definitions() { return TOOL_DEFINITIONS; }

    Map<String, Object> search(Map<String, Object> arguments) {
        SchemaCheck.validate(arguments, SEARCH_SCHEMA);
        var query = stringArg(arguments, "query");
        var scope = stringArg(arguments, "scope");
        var tag = stringArg(arguments, "tag");
        var method = stringArg(arguments, "method");
        var path = stringArg(arguments, "path");
        int limit = intArg(arguments, "limit", DEFAULT_LIMIT);
        var rawOffset = decimalArg(arguments, "offset");

        if (query.isEmpty() && tag.isEmpty() && method.isEmpty() && path.isEmpty() && scope.isEmpty()) {
            if (!topics.containsKey("all")) {
                return Json.map("totalOperations", index.size(), "topics", topics,
                        "hint", "Pass scope and tag to narrow results. Global operations still require applicable permissions.");
            }
            return Json.map(
                    "totalOperations", index.size(),
                    "tags", tagSummary,
                    "hint", "Pass query, tag, method, or path to search matching operations.");
        }

        var tokens = query.isEmpty() ? List.<String>of()
                : java.util.Arrays.stream(WHITESPACE.split(query.toLowerCase(Locale.ROOT))).filter(s -> !s.isEmpty()).toList();
        var tagLower = tag.toLowerCase(Locale.ROOT);
        var pathLower = path.toLowerCase(Locale.ROOT);

        record Scored(CompiledTool tool, int depth, int score) {}
        var matches = new ArrayList<Scored>();
        for (var entry : index) {
            if (!scope.isEmpty() && !scope.equals("all") && !entry.tool.scopes.contains(scope)) continue;
            if (!method.isEmpty() && !entry.tool.method.equals(method)) continue;
            if (!pathLower.isEmpty() && !entry.pathLower.contains(pathLower)) continue;
            if (!tagLower.isEmpty() && !entry.matchesTag(tagLower)) continue;
            int score = 0;
            boolean matched = true;
            for (var token : tokens) {
                int tokenScore = 0;
                if (entry.nameLower.equals(token)) tokenScore = 100;
                else if (entry.nameLower.contains(token)) tokenScore = 40;
                if (entry.tagsLower.contains(token)) tokenScore = Math.max(tokenScore, 35);
                if (entry.pathLower.contains(token)) tokenScore = Math.max(tokenScore, 30);
                if (entry.titleLower.contains(token)) tokenScore = Math.max(tokenScore, 20);
                if (entry.descLower.contains(token)) tokenScore = Math.max(tokenScore, 5);
                if (tokenScore == 0) { matched = false; break; }
                score += tokenScore;
            }
            if (!matched) continue;
            if (!tagLower.isEmpty() && entry.matchesTagExact(tagLower)) score += 25;
            matches.add(new Scored(entry.tool, entry.depth, score));
        }
        matches.sort(Comparator.<Scored>comparingInt(Scored::score).reversed()
                .thenComparingInt(Scored::depth)
                .thenComparing(s -> s.tool.name));

        var page = new ArrayList<Map<String, Object>>();
        int start = rawOffset.compareTo(BigDecimal.valueOf(matches.size())) >= 0 ? matches.size() : rawOffset.intValue();
        int end = (int) Math.min(matches.size(), (long) start + limit);
        for (int i = start; i < end; i++) {
            var tool = matches.get(i).tool;
            var item = Json.map("operation", tool.name, "method", tool.method, "path", tool.path);
            if (!tool.title.isEmpty()) item.put("title", tool.title);
            if (!tool.tags.isEmpty()) item.put("tags", tool.tags);
            if (!tool.scopes.isEmpty()) item.put("scopes", tool.scopes);
            if (tool.guidance.containsKey("effects")) item.put("effects", tool.guidance.get("effects"));
            page.add(item);
        }
        Object offsetValue = rawOffset.compareTo(MAX_INT) <= 0 ? rawOffset.intValue() : rawOffset;
        var result = Json.map("totalMatches", matches.size(), "offset", offsetValue, "limit", limit, "operations", page);
        if (!matches.isEmpty() && tagDescriptions.containsKey(tag)) result.put("topicDescription", tagDescriptions.get(tag));
        return result;
    }

    Map<String, Object> describe(Map<String, Object> arguments) {
        SchemaCheck.validate(arguments, DESCRIBE_SCHEMA);
        var requested = new LinkedHashSet<String>();
        var single = stringArg(arguments, "operation");
        if (!single.isEmpty()) requested.add(single);
        if (arguments.get("operations") instanceof List<?> list) {
            for (var item : list) requested.add(Json.string(item).strip());
        }
        if (requested.isEmpty()) throw new IllegalArgumentException("Provide operation or operations");
        if (requested.size() > MAX_DESCRIBE) throw new IllegalArgumentException("At most " + MAX_DESCRIBE + " operations may be described at once");

        var missing = new ArrayList<String>();
        var described = new ArrayList<Map<String, Object>>(requested.size());
        for (var name : requested) {
            var tool = tools.get(name);
            if (tool == null) { missing.add(name); continue; }
            var item = new LinkedHashMap<String, Object>();
            item.put("operation", tool.name);
            item.put("method", tool.method);
            item.put("path", tool.path);
            if (!tool.tags.isEmpty()) item.put("tags", tool.tags);
            if (!tool.title.isEmpty()) item.put("title", tool.title);
            if (!tool.description.isEmpty()) item.put("description", tool.description);
            if (tool.definition.containsKey("annotations")) item.put("annotations", tool.definition.get("annotations"));
            item.put("inputSchema", tool.definition.get("inputSchema"));
            if (tool.definition.containsKey("outputSchema")) item.put("outputSchema", tool.definition.get("outputSchema"));
            if (!tool.scopes.isEmpty()) item.put("scopes", tool.scopes);
            if (!tool.guidance.isEmpty()) item.put("guidance", tool.guidance);
            described.add(item);
        }
        if (!missing.isEmpty()) throw new IllegalArgumentException("Unknown operation(s): " + String.join(", ", missing) + ". Use search_operations to find valid operation names.");
        return Json.map("operations", described);
    }

    CallTarget parseCall(Map<String, Object> arguments) {
        SchemaCheck.validate(arguments, CALL_SCHEMA);
        var operation = Json.string(arguments.get("operation"));
        var opArgs = arguments.containsKey("arguments") ? Json.object(arguments.get("arguments")) : Map.<String, Object>of();
        return new CallTarget(operation, opArgs);
    }

    private static String stringArg(Map<String, Object> arguments, String key) {
        return arguments.get(key) instanceof String value ? value.strip() : "";
    }

    private static int intArg(Map<String, Object> arguments, String key, int fallback) {
        return arguments.get(key) instanceof Number number ? number.intValue() : fallback;
    }

    private static BigDecimal decimalArg(Map<String, Object> arguments, String key) {
        if (!(arguments.get(key) instanceof Number number)) return BigDecimal.ZERO;
        return number instanceof BigDecimal bd ? bd : new BigDecimal(number.toString());
    }
}
