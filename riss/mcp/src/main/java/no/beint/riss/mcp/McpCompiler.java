package no.beint.riss.mcp;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Collections;
import java.util.IdentityHashMap;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.regex.Pattern;

/** Compiles AgentsAPI 1 JSON into a portable catalog, without loading application classes. */
public final class McpCompiler {
    private static final Set<String> METHODS = Set.of("get", "post", "put", "patch", "delete", "head", "options");
    private static final Set<String> READ_ONLY_METHODS = Set.of("get", "head", "options");
    private static final Set<String> PARAMETER_LOCATIONS = Set.of("path", "query", "header");
    private static final Set<String> QUERY_STYLES = Set.of("form", "deepObject", "spaceDelimited", "pipeDelimited");
    private static final Set<String> NON_QUERY_STYLES = Set.of("simple");
    private static final String[] ANNOTATION_HINTS = {"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"};
    private static final String[] GUIDANCE_KEYS = {"keywords", "effects", "preconditions", "retry", "outcomes", "deprecated"};
    private static final Set<String> GENERIC_SUMMARIES = Set.of("get", "list", "create", "update", "delete");
    private static final Pattern OPERATION_ID_PATTERN = Pattern.compile("[A-Za-z0-9_.-]{1,128}");
    static final Pattern HEADER_NAME_PATTERN = Pattern.compile("[!#$%&'*+.^_`|~0-9A-Za-z-]+");
    private static final Pattern PATH_PARAM_PATTERN = Pattern.compile("[A-Za-z_][A-Za-z0-9_]*");
    private static final Set<String> BLOCKED_HEADERS = Set.of("authorization", "cookie", "host", "connection",
            "content-length", "content-type", "transfer-encoding", "upgrade", "expect", "proxy-authorization",
            "forwarded", "accept", "te", "trailer");

    private McpCompiler() {}

    public record Result(byte[] catalog, int tools, List<String> excluded) {
        public Result { catalog = catalog.clone(); excluded = List.copyOf(excluded); }
        @Override public byte[] catalog() { return catalog.clone(); }
    }

    public static Result compile(byte[] spec) { return compile(spec, Set.of(), false); }

    public static Result compile(byte[] spec, Set<String> includedOperations, boolean readOnly) {
        var document = Json.object(Json.parse(spec));
        AgentsApi.checkVersion(document);
        var definitions = Json.object(document.get("schemas"));
        var routes = new LinkedHashSet<String>();
        var tools = new TreeMap<String, Object>();
        var excluded = new ArrayList<String>();
        var found = new LinkedHashSet<String>();
        for (var entry : Json.object(document.get("operations")).entrySet()) {
            var name = entry.getKey();
            var card = Json.object(entry.getValue());
            var path = normalizePath(Json.string(card.get("path")));
            validatePath(path);
            var method = Json.string(card.get("method")).toLowerCase(Locale.ROOT);
            if (!METHODS.contains(method)) throw new IllegalArgumentException("Unsupported method: " + method);
            if (!routes.add(method + " " + path)) throw new IllegalArgumentException("Duplicate route: " + method + " " + path);
            if (!includedOperations.isEmpty() && !includedOperations.contains(name)) continue;
            found.add(name);
            if (readOnly && !READ_ONLY_METHODS.contains(method)) continue;
            try {
                tools.put(name, compileTool(document, definitions, bind(document, name, card), method, path));
            } catch (UnsupportedOperationException e) {
                if (!includedOperations.isEmpty()) throw new IllegalArgumentException(name + ": " + e.getMessage());
                excluded.add(name + ": " + e.getMessage());
            }
        }
        if (!found.containsAll(includedOperations)) {
            var missing = new LinkedHashSet<>(includedOperations);
            missing.removeAll(found);
            throw new IllegalArgumentException("Unknown operations: " + missing);
        }
        if (tools.isEmpty()) throw new IllegalArgumentException("No supported operations selected");
        var catalog = Json.map("format", 1, "name", document.getOrDefault("title", "API"),
                "version", document.getOrDefault("version", "1"), "tools", new ArrayList<>(tools.values()));
        var catalogTags = catalogTags(document);
        if (!catalogTags.isEmpty()) catalog.put("tags", catalogTags);
        return new Result(Json.bytes(catalog), tools.size(), excluded);
    }

    private static Map<String, Object> compileTool(Map<String, Object> document, Map<String, Object> definitions,
            Map<String, Object> operation, String method, String path) {
        var name = Json.string(operation.get("operationId"));
        if (!OPERATION_ID_PATTERN.matcher(name).matches()) throw new IllegalArgumentException("Invalid MCP operationId: " + name);
        var prefix = "#/schemas/";
        var input = Json.map("type", "object", "properties", new LinkedHashMap<>(), "additionalProperties", false);
        var groups = Json.object(input.get("properties"));
        var requiredGroups = new ArrayList<String>();
        var bindings = new ArrayList<Object>();
        for (var value : Json.list(operation.get("parameters"))) {
            var parameter = Json.object(value);
            var location = Json.string(parameter.get("in"));
            var parameterName = Json.string(parameter.get("name"));
            if (credentialParameter(document, location, parameterName)) continue;
            if (location.equals("header") && !allowedHeader(parameterName)) continue;
            if (!PARAMETER_LOCATIONS.contains(location))
                throw new UnsupportedOperationException("Unsupported parameter location: " + location);
            var groupName = location.equals("header") ? "headers" : location;
            var group = Json.object(groups.computeIfAbsent(groupName,
                    _ -> Json.map("type", "object", "properties", new LinkedHashMap<>(), "additionalProperties", false)));
            var schema = new LinkedHashMap<>(Json.object(parameter.getOrDefault("schema", Map.of())));
            if (parameter.containsKey("description")) schema.putIfAbsent("description", parameter.get("description"));
            if (parameter.containsKey("example")) schema.putIfAbsent("examples", List.of(parameter.get("example")));
            Json.object(group.get("properties")).put(parameterName, schema);
            boolean required = location.equals("path") || Boolean.TRUE.equals(parameter.get("required"));
            if (required) {
                @SuppressWarnings("unchecked") var requiredParameters = (List<String>) group.computeIfAbsent("required", _ -> new ArrayList<String>());
                requiredParameters.add(parameterName);
                if (!requiredGroups.contains(groupName)) requiredGroups.add(groupName);
            }
            var style = parameter.getOrDefault("style", location.equals("query") ? "form" : "simple");
            if (!(location.equals("query") ? QUERY_STYLES : NON_QUERY_STYLES).contains(style))
                throw new UnsupportedOperationException("Unsupported parameter style: " + style);
            bindings.add(Json.map("group", groupName, "name", parameterName, "style", style,
                    "explode", parameter.getOrDefault("explode", style.equals("form")), "required", required));
        }
        String bodyType = "";
        var bodyParts = new LinkedHashMap<String, Object>();
        if (operation.get("requestBody") != null) {
            var request = resolve(document, operation.get("requestBody"));
            var content = Json.object(request.get("content"));
            bodyType = jsonMediaType(content);
            if (bodyType == null && content.containsKey("multipart/form-data")) bodyType = "multipart/form-data";
            if (bodyType == null) throw new UnsupportedOperationException("Unsupported request media type: " + content.keySet());
            var media = Json.object(content.get(bodyType));
            Object bodySchema = media.getOrDefault("schema", Map.of());
            if (bodyType.equals("multipart/form-data")) {
                var root = new LinkedHashMap<>(resolve(document, bodySchema));
                var properties = new LinkedHashMap<String, Object>();
                for (var property : Json.object(root.get("properties")).entrySet()) {
                    var field = resolve(document, property.getValue());
                    boolean array = "array".equals(field.get("type")) || field.get("type") instanceof List<?> types && types.contains("array");
                    var item = array ? resolve(document, field.get("items")) : field;
                    boolean file = "binary".equals(item.get("format"));
                    var encoding = Json.objectOrEmpty(Json.objectOrEmpty(media.get("encoding")).get(property.getKey()));
                    String partType = String.valueOf(encoding.getOrDefault("contentType",
                            file ? "application/octet-stream" : isObjectSchema(document, item, Collections.newSetFromMap(new IdentityHashMap<>())) ? "application/json" : "text/plain; charset=utf-8"));
                    bodyParts.put(property.getKey(), Json.map("file", file, "array", array, "contentType", partType));
                    if (file) {
                        Object converted = Json.map("type", "object", "properties", Json.map("filename", Json.map("type", "string", "minLength", 1),
                                "base64", Json.map("type", "string", "contentEncoding", "base64"), "contentType", Json.map("type", "string")),
                                "required", List.of("filename", "base64"), "additionalProperties", false);
                        if (array) converted = Json.map("type", "array", "items", converted);
                        if (field.get("type") instanceof List<?> types && types.contains("null")) converted = Json.map("anyOf", List.of(converted, Json.map("type", "null")));
                        properties.put(property.getKey(), converted);
                    } else properties.put(property.getKey(), property.getValue());
                }
                root.put("properties", properties);
                root.put("additionalProperties", false);
                bodySchema = root;
            }
            groups.put("body", bodySchema);
            if (Boolean.TRUE.equals(request.get("required"))) requiredGroups.add("body");
        }
        if (!requiredGroups.isEmpty()) input.put("required", requiredGroups);
        var tool = Json.map("name", name, "description", description(operation, method, path),
                "inputSchema", selfContained(input, definitions, prefix));
        var summary = summary(operation, path);
        if (!summary.isBlank()) tool.put("title", summary);
        var hints = new LinkedHashMap<String, Object>();
        switch (method) {
            case "get", "head", "options" -> {
                hints.put("readOnlyHint", true);
                hints.put("destructiveHint", false);
                hints.put("idempotentHint", true);
            }
            case "put" -> {
                hints.put("readOnlyHint", false);
                hints.put("idempotentHint", true);
            }
            case "delete" -> {
                hints.put("readOnlyHint", false);
                hints.put("destructiveHint", true);
            }
            case "post", "patch" -> hints.put("readOnlyHint", false);
        }
        if (operation.get("x-mcp-annotations") instanceof Map<?, ?> annotations) {
            for (var hint : ANNOTATION_HINTS) {
                if (annotations.get(hint) instanceof Boolean value) hints.put(hint, value);
            }
        }
        if (!hints.isEmpty()) tool.put("annotations", hints);
        var resultSchemas = new ArrayList<Object>();
        boolean allJson = true;
        for (var responseEntry : Json.object(operation.get("responses")).entrySet()) {
            if (!responseEntry.getKey().startsWith("2")) continue;
            var response = resolve(document, responseEntry.getValue());
            var content = Json.objectOrEmpty(response.get("content"));
            if (content.isEmpty() || method.equals("head")) { resultSchemas.add(Json.map("type", "null")); continue; }
            var mediaType = jsonMediaType(content);
            if (mediaType == null) { allJson = false; continue; }
            resultSchemas.add(Json.object(content.get(mediaType)).getOrDefault("schema", Map.of()));
        }
        if (allJson && !resultSchemas.isEmpty()) {
            Object resultSchema = resultSchemas.size() == 1 ? resultSchemas.getFirst() : Json.map("anyOf", resultSchemas);
            tool.put("outputSchema", selfContained(Json.map("type", "object", "properties",
                    Json.map("status", Json.map("type", "integer"), "result", resultSchema),
                    "required", List.of("status", "result")), definitions, prefix));
        }
        var entry = Json.map("tool", tool, "method", method.toUpperCase(Locale.ROOT), "path", path,
                "parameters", bindings, "bodyType", bodyType, "bodyParts", bodyParts);
        if (operation.containsKey("guidance")) entry.put("guidance", operation.get("guidance"));
        if (operation.containsKey("scopes")) entry.put("scopes", operation.get("scopes"));
        var tags = operationTags(operation);
        if (!tags.isEmpty()) entry.put("tags", tags);
        return entry;
    }

    private static List<String> operationTags(Map<String, Object> operation) {
        if (!(operation.get("tags") instanceof List<?> raw)) return List.of();
        var seen = new LinkedHashSet<String>();
        for (var item : raw) {
            if (item instanceof String tag && !tag.isBlank()) seen.add(tag.strip());
        }
        return List.copyOf(seen);
    }

    private static Map<String, Object> bind(Map<String, Object> catalog, String id, Map<String, Object> card) {
        var headers = Json.objectOrEmpty(catalog.get("headers"));
        var responses = Json.objectOrEmpty(catalog.get("responses"));
        var parameters = new ArrayList<Object>();
        Json.objectOrEmpty(card.get("inputs")).forEach((location, group) ->
                Json.object(group).forEach((name, input) -> {
                    var parameter = new LinkedHashMap<>(Json.object(input));
                    parameter.put("in", location);
                    parameter.put("name", name);
                    parameters.add(parameter);
                }));
        for (var header : Json.list(card.getOrDefault("headers", List.of()))) {
            var parameter = new LinkedHashMap<>(Json.object(headers.get(header)));
            parameter.put("in", "header");
            parameter.put("name", Json.string(header));
            parameters.add(parameter);
        }
        var returns = new LinkedHashMap<>(Json.objectOrEmpty(card.get("returns")));
        for (var code : Json.list(card.getOrDefault("sharedResponses", List.of())))
            returns.put(Json.string(code), Json.object(responses.get(code)));
        var operation = Json.map("operationId", id, "parameters", parameters, "responses", returns,
                "requestBody", card.get("body"), "summary", card.get("title"), "tags", card.get("topics"),
                "description", card.getOrDefault("description", ""));
        if (card.containsKey("scopes")) operation.put("scopes", card.get("scopes"));
        if (card.containsKey("x-mcp-annotations")) operation.put("x-mcp-annotations", card.get("x-mcp-annotations"));
        var guidance = new LinkedHashMap<String, Object>();
        for (var key : GUIDANCE_KEYS)
            if (card.containsKey(key)) guidance.put(key, card.get(key));
        if (!guidance.isEmpty()) operation.put("guidance", guidance);
        return operation;
    }

    private static List<Map<String, Object>> catalogTags(Map<String, Object> document) {
        var result = new ArrayList<Map<String, Object>>();
        Json.object(document.get("topics")).forEach((name, description) -> {
            var entry = Json.map("name", name);
            if (description instanceof String desc && !desc.isBlank()) entry.put("description", desc.strip());
            result.add(entry);
        });
        return result;
    }

    static boolean allowedHeader(String name) {
        var lower = name.toLowerCase(Locale.ROOT);
        return HEADER_NAME_PATTERN.matcher(name).matches() && !BLOCKED_HEADERS.contains(lower)
                && !lower.startsWith("proxy-") && !lower.startsWith("sec-") && !lower.startsWith("x-forwarded-");
    }

    private static boolean credentialParameter(Map<String, Object> document, String location, String name) {
        var schemes = Json.objectOrEmpty(document.get("schemes"));
        for (var value : schemes.values()) {
            var scheme = resolve(document, value);
            if (!"apiKey".equals(scheme.get("type")) || !location.equals(scheme.get("in"))) continue;
            var key = Json.string(scheme.get("name"));
            if (location.equals("header") ? key.equalsIgnoreCase(name) : key.equals(name)) return true;
        }
        return false;
    }

    static void validatePath(String path) {
        if (!path.startsWith("/") || path.startsWith("//") || path.contains("?") || path.contains("#")
                || path.contains("\\") || path.contains("%") || path.chars().anyMatch(c -> c <= 0x20 || c == 127))
            throw new IllegalArgumentException("Unsafe API path: " + path);
        for (var segment : path.split("/")) if (segment.equals(".") || segment.equals(".."))
            throw new IllegalArgumentException("Unsafe API path: " + path);
    }

    private static String normalizePath(String path) {
        var result = new StringBuilder();
        for (int i = 0; i < path.length(); i++) {
            char c = path.charAt(i);
            if (c != '{') { result.append(c); continue; }
            int start = ++i;
            int depth = 1;
            while (i < path.length() && depth > 0) {
                c = path.charAt(i);
                if (c == '\\') i++;
                else if (c == '{') depth++;
                else if (c == '}') depth--;
                if (depth > 0) i++;
            }
            if (depth != 0) throw new IllegalArgumentException("Unclosed path parameter: " + path);
            var name = path.substring(start, i).split(":", 2)[0];
            if (!PATH_PARAM_PATTERN.matcher(name).matches()) throw new IllegalArgumentException("Invalid path parameter: " + name);
            result.append('{').append(name).append('}');
        }
        return result.toString();
    }

    private static String description(Map<String, Object> operation, String method, String path) {
        var summary = summary(operation, path);
        var description = String.valueOf(operation.getOrDefault("description", ""));
        if (summary.isBlank() && description.isBlank()) return method.toUpperCase(Locale.ROOT) + " " + path;
        return summary.isBlank() ? description : description.isBlank() || summary.equals(description) ? summary : summary + "\n\n" + description;
    }

    private static String summary(Map<String, Object> operation, String path) {
        var summary = operation.get("summary") instanceof String value ? value.strip() : "";
        return GENERIC_SUMMARIES.contains(summary.toLowerCase(Locale.ROOT))
                ? summary + " " + path : summary;
    }

    private static String jsonMediaType(Map<String, Object> content) {
        if (content.containsKey("application/json")) return "application/json";
        return content.keySet().stream().filter(it -> it.startsWith("application/") && it.endsWith("+json")).sorted().findFirst().orElse(null);
    }

    private static boolean isObjectSchema(Map<String, Object> document, Object raw, Set<Map<String, Object>> visited) {
        if (!(raw instanceof Map<?, ?>)) return false;
        var schema = resolve(document, raw);
        if (!visited.add(schema)) return false;
        if (schema.containsKey("properties") || schema.containsKey("additionalProperties")) return true;
        var type = schema.get("type");
        if ("object".equals(type) || type instanceof List<?> types && types.contains("object")) return true;
        for (var combinator : List.of("anyOf", "oneOf", "allOf")) {
            if (schema.get(combinator) instanceof List<?> variants) {
                for (var variant : variants) {
                    if (isObjectSchema(document, variant, visited)) return true;
                }
            }
        }
        return false;
    }

    private static Map<String, Object> resolve(Map<String, Object> document, Object value) {
        var result = Json.object(value);
        var visited = new LinkedHashSet<String>();
        while (result.containsKey("$ref")) {
            var ref = Json.string(result.get("$ref"));
            if (!ref.startsWith("#/schemas/") || !visited.add(ref))
                throw new IllegalArgumentException("Unsupported or cyclic document reference: " + ref);
            Object target = document;
            for (var token : ref.substring(2).split("/")) target = Json.object(target).get(token.replace("~1", "/").replace("~0", "~"));
            result = Json.object(target);
        }
        return result;
    }

    private static Map<String, Object> selfContained(Map<String, Object> schema, Map<String, Object> definitions, String prefix) {
        var pending = new ArrayDeque<String>();
        var result = Json.object(rewrite(schema, pending, prefix));
        var included = new TreeMap<String, Object>();
        while (!pending.isEmpty()) {
            var ref = pending.removeFirst();
            if (included.containsKey(ref)) continue;
            var key = ref.replace("~1", "/").replace("~0", "~");
            if (!definitions.containsKey(key)) throw new IllegalArgumentException("Missing schema: " + ref);
            included.put(ref, rewrite(definitions.get(key), pending, prefix));
        }
        if (!included.isEmpty()) {
            var defs = new LinkedHashMap<String, Object>();
            included.forEach((key, value) -> defs.put(key.replace("~1", "/").replace("~0", "~"), value));
            result.put("$defs", defs);
        }
        return result;
    }

    private static Object rewrite(Object value, ArrayDeque<String> pending, String prefix) {
        if (value instanceof Boolean) return value;
        var out = new TreeMap<String, Object>();
        Json.object(value).forEach((key, item) -> {
            switch (key) {
                case "$ref" -> {
                    var ref = Json.string(item);
                    if (!ref.startsWith(prefix)) throw new IllegalArgumentException("Unsupported schema reference: " + ref);
                    var name = ref.substring(prefix.length());
                    pending.add(name);
                    out.put(key, "#/$defs/" + name);
                }
                case "properties", "patternProperties", "dependentSchemas", "$defs" -> {
                    var schemas = new TreeMap<String, Object>();
                    Json.object(item).forEach((name, schema) -> schemas.put(name, rewrite(schema, pending, prefix)));
                    out.put(key, schemas);
                }
                case "items", "additionalProperties", "unevaluatedProperties", "unevaluatedItems", "propertyNames", "contains", "not", "if", "then", "else", "contentSchema" -> out.put(key, rewrite(item, pending, prefix));
                case "allOf", "anyOf", "oneOf", "prefixItems" -> out.put(key, Json.list(item).stream().map(schema -> rewrite(schema, pending, prefix)).toList());
                case "$id", "$dynamicRef", "$anchor", "$dynamicAnchor" -> throw new UnsupportedOperationException("Schema scope/dynamic references require an explicit adapter: " + key);
                case "x-mcp-header" -> throw new UnsupportedOperationException("Custom MCP parameter-header mirroring is not supported");
                default -> out.put(key, item);
            }
        });
        return out;
    }
}
