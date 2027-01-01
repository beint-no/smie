package no.beint.riss.mcp;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/** Thread-safe, stateless tools protocol engine. Tool discovery is encoded once at construction. */
public final class McpRuntime {
    public static final List<String> PROTOCOL_VERSIONS = List.of("2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26");
    /** Tool exposure mode: DIRECT lists every operation; DISCOVERY exposes compact search/describe/call tools. */
    public enum Mode { DIRECT, DISCOVERY }
    /** Value-free output-validation diagnostics; instancePath is a JSON Pointer. */
    public record SchemaDiagnostic(String instancePath, String keyword, String expected, String actual) {}

    public static final int MAX_REQUEST_BYTES = 1024 * 1024;
    private static final String CURRENT = PROTOCOL_VERSIONS.getFirst();
    private static final String VERSION_META = "io.modelcontextprotocol/protocolVersion";
    private static final byte[] CLOSE_OBJECT = new byte[]{'}'};
    private static final byte[] TOOL_RESULT_SUFFIX = ",\"isError\":false}}".getBytes(StandardCharsets.UTF_8);
    private static final String[] ERROR_FIELDS = {"detail", "message", "error"};
    private final Map<String, CompiledTool> tools;
    private final byte[] toolListCurrent;
    private final byte[] toolListLegacy;
    private final Mode mode;
    private final McpDiscovery discovery;
    private final Map<String, Object> info;
    private final McpExecutor executor;
    private final int maxRequestBytes;

    /** Returns the packaged Riss MCP implementation version, or {@code "unknown"} when running outside a JAR. */
    public static String version() {
        var version = McpRuntime.class.getPackage().getImplementationVersion();
        return version == null || version.isBlank() ? "unknown" : version;
    }

    public static final class Reply {
        private final int status;
        private final byte[][] chunks;
        private final int size;
        private final boolean error;
        private final boolean unknownId;

        private Reply(int status, byte[] body) { this(status, body, false, false); }

        private Reply(int status, byte[] body, boolean error, boolean unknownId) {
            this.status = status;
            this.chunks = new byte[][]{body};
            this.size = body.length;
            this.error = error;
            this.unknownId = unknownId;
        }

        private Reply(int status, byte[]... chunks) {
            this.status = status;
            this.chunks = chunks;
            int total = 0;
            for (var chunk : chunks) total += chunk.length;
            this.size = total;
            this.error = false;
            this.unknownId = false;
        }

        public int status() { return status; }

        /** True when this reply is a JSON-RPC error or an MCP tool error ({@code isError: true}). */
        public boolean isError() { return error; }

        public byte[] body() {
            if (chunks.length == 1) return chunks[0].clone();
            var combined = new byte[size];
            int offset = 0;
            for (var chunk : chunks) {
                System.arraycopy(chunk, 0, combined, offset, chunk.length);
                offset += chunk.length;
            }
            return combined;
        }

        public int size() { return size; }

        public void writeTo(java.io.OutputStream output) throws IOException {
            for (var chunk : chunks) {
                if (chunk.length > 0) output.write(chunk);
            }
        }

        Reply forVersion(String version) {
            if (!unknownId || !CURRENT.equals(version)) return this;
            var message = Json.object(Json.parse(chunks[0]));
            message.remove("id");
            return new Reply(status, Json.bytes(message), error, false);
        }
    }

    public McpRuntime(byte[] catalogBytes, McpExecutor executor) {
        this(catalogBytes, executor, MAX_REQUEST_BYTES, Mode.DIRECT);
    }

    public McpRuntime(byte[] catalogBytes, McpExecutor executor, int maxRequestBytes) {
        this(catalogBytes, executor, maxRequestBytes, Mode.DIRECT);
    }

    public McpRuntime(byte[] catalogBytes, McpExecutor executor, Mode mode) {
        this(catalogBytes, executor, MAX_REQUEST_BYTES, mode);
    }

    public McpRuntime(byte[] catalogBytes, McpExecutor executor, int maxRequestBytes, Mode mode) {
        if (maxRequestBytes < 1024 || maxRequestBytes > 64 * 1024 * 1024) throw new IllegalArgumentException("Request limit must be between 1 KiB and 64 MiB");
        this.maxRequestBytes = maxRequestBytes;
        this.mode = java.util.Objects.requireNonNull(mode);
        if (catalogBytes.length > 64 * 1024 * 1024) throw new IllegalArgumentException("Catalog exceeds 64 MiB");
        var catalog = Json.object(Json.parse(catalogBytes));
        if (!(catalog.get("format") instanceof Number format) || format.intValue() != 1) throw new IllegalArgumentException("Unsupported catalog format");
        this.executor = java.util.Objects.requireNonNull(executor);
        info = Json.map("name", Json.string(catalog.get("name")), "version", Json.string(catalog.get("version")));
        var toolMap = new LinkedHashMap<String, CompiledTool>();
        var definitions = new ArrayList<Object>();
        for (var value : Json.list(catalog.get("tools"))) {
            var tool = new CompiledTool(value);
            if (toolMap.putIfAbsent(tool.name, tool) != null) throw new IllegalArgumentException("Duplicate tool: " + tool.name);
            definitions.add(tool.definition);
        }
        tools = Map.copyOf(toolMap);
        discovery = mode == Mode.DISCOVERY ? new McpDiscovery(tools, catalog.get("tags")) : null;
        var listed = mode == Mode.DISCOVERY ? McpDiscovery.definitions() : definitions;
        toolListCurrent = Json.bytes(Json.map("resultType", "complete", "tools", listed, "ttlMs", 3600000, "cacheScope", "private"));
        toolListLegacy = Json.bytes(Json.map("tools", listed));
    }

    public int toolCount() { return tools.size(); }
    public int maxRequestBytes() { return maxRequestBytes; }
    public Mode mode() { return mode; }

    /** Null headers select stdio; HTTP headers must be supplied without combining duplicate values. */
    public Reply handle(byte[] requestBytes, Map<String, String> headers) {
        return handle(requestBytes, headers, executor);
    }

    /** Uses a request-scoped executor while sharing the immutable catalog and encoded tool discovery. */
    public Reply handle(byte[] requestBytes, Map<String, String> headers, McpExecutor requestExecutor) {
        return handle(requestBytes, headers, requestExecutor, diagnostic -> {});
    }

    /** Reports output failures to a request-scoped observer, without exposing diagnostics to the client. */
    public Reply handle(byte[] requestBytes, Map<String, String> headers, McpExecutor requestExecutor,
                        java.util.function.Consumer<SchemaDiagnostic> diagnostics) {
        var reply = process(requestBytes, headers, java.util.Objects.requireNonNull(requestExecutor),
                java.util.Objects.requireNonNull(diagnostics));
        if (headers != null && reply.unknownId) for (var entry : headers.entrySet())
            if (entry.getKey().equalsIgnoreCase("MCP-Protocol-Version")) return reply.forVersion(entry.getValue());
        return reply;
    }

    Reply handleParsed(Object parsed) {
        return process(parsed, null, executor, diagnostic -> {});
    }

    private Reply process(byte[] requestBytes, Map<String, String> headers, McpExecutor requestExecutor, java.util.function.Consumer<SchemaDiagnostic> diagnostics) {
        if (requestBytes.length > maxRequestBytes) return error(413, null, -32600, "Request exceeds byte limit");
        Object parsed;
        try { parsed = Json.parse(requestBytes); }
        catch (IllegalArgumentException e) { return error(400, null, -32700, "Parse error"); }
        return process(parsed, headers, requestExecutor, diagnostics);
    }

    private Reply process(Object parsed, Map<String, String> headers, McpExecutor requestExecutor, java.util.function.Consumer<SchemaDiagnostic> diagnostics) {
        if (!(parsed instanceof Map<?, ?>)) return error(400, null, -32600, "Expected a single JSON-RPC request");
        var request = Json.object(parsed);
        Object id = request.get("id");
        boolean notification = !request.containsKey("id");
        if (!"2.0".equals(request.get("jsonrpc")) || !(request.get("method") instanceof String method)
                || !notification && !(id instanceof String || id instanceof Number))
            return error(400, null, -32600, "Invalid JSON-RPC request");
        if (request.containsKey("params") && !(request.get("params") instanceof Map<?, ?>))
            return error(400, id, -32602, "params must be an object");
        var params = Json.objectOrEmpty(request.get("params"));
        if (params.containsKey("_meta") && !(params.get("_meta") instanceof Map<?, ?>))
            return error(400, id, -32602, "_meta must be an object");
        var meta = Json.objectOrEmpty(params.get("_meta"));
        Map<String, String> normalized;
        if (headers == null || headers.isEmpty()) {
            normalized = Map.of();
        } else {
            normalized = LinkedHashMap.newLinkedHashMap(headers.size());
            headers.forEach((key, value) -> {
                if (value != null) normalized.put(key.toLowerCase(Locale.ROOT), value);
            });
        }
        var version = normalized.getOrDefault("mcp-protocol-version", String.valueOf(meta.getOrDefault(VERSION_META, "2025-03-26")));
        if (headers != null && meta.containsKey(VERSION_META) && !java.util.Objects.equals(meta.get(VERSION_META), normalized.get("mcp-protocol-version")))
            return error(400, id, -32020, "Protocol version header does not match request metadata");
        if (!PROTOCOL_VERSIONS.contains(version)) return unsupported(id, version);
        if (CURRENT.equals(version)) {
            if (headers != null && (!version.equals(normalized.get("mcp-protocol-version")) || !version.equals(meta.get(VERSION_META)) || !method.equals(normalized.get("mcp-method"))
                    || method.equals("tools/call") && !java.util.Objects.equals(params.get("name"), decodeHeader(normalized.get("mcp-name")))))
                return error(400, id, -32020, "Required HTTP headers are missing or do not match the request");
            if (!CURRENT.equals(meta.get(VERSION_META)) || !(meta.get("io.modelcontextprotocol/clientCapabilities") instanceof Map<?, ?>))
                return error(400, id, -32602, "Required request metadata is missing");
        }
        if (notification) {
            if (method.startsWith("notifications/")) return new Reply(202, new byte[0]);
            return error(400, null, -32600, "This method requires a request id");
        }
        try {
            return switch (method) {
                case "initialize" -> initialize(id, params);
                case "server/discover" -> result(id, Json.map("resultType", "complete", "supportedVersions", PROTOCOL_VERSIONS,
                        "capabilities", capabilities(), "_meta", Json.map("io.modelcontextprotocol/serverInfo", info), "ttlMs", 3600000, "cacheScope", "private"));
                case "ping" -> result(id, Json.map("resultType", "complete"));
                case "tools/list" -> list(id, params, version);
                case "tools/call" -> call(id, params, requestExecutor, diagnostics);
                default -> error(CURRENT.equals(version) && headers != null ? 404 : 200, id, -32601, "Method not found");
            };
        } catch (IllegalArgumentException e) {
            return error(200, id, -32602, e.getMessage());
        } catch (RuntimeException e) {
            return error(200, id, -32603, "Internal error");
        }
    }

    private Reply initialize(Object id, Map<String, Object> params) {
        var requested = Json.string(params.get("protocolVersion"));
        Json.object(params.get("capabilities"));
        var client = Json.object(params.get("clientInfo"));
        Json.string(client.get("name"));
        Json.string(client.get("version"));
        var negotiated = PROTOCOL_VERSIONS.contains(requested) && !requested.equals(CURRENT) ? requested : "2025-11-25";
        return result(id, Json.map("protocolVersion", negotiated, "capabilities", capabilities(), "serverInfo", info));
    }

    private Reply list(Object id, Map<String, Object> params, String version) {
        if (params.containsKey("cursor")) return error(200, id, -32602, "Tool discovery is not paginated; request tools/list without a cursor");
        var prefix = ("{\"jsonrpc\":\"2.0\",\"id\":" + Json.write(id) + ",\"result\":").getBytes(StandardCharsets.UTF_8);
        return new Reply(200, prefix, CURRENT.equals(version) ? toolListCurrent : toolListLegacy, CLOSE_OBJECT);
    }

    private Reply call(Object id, Map<String, Object> params, McpExecutor requestExecutor, java.util.function.Consumer<SchemaDiagnostic> diagnostics) {
        var name = Json.string(params.get("name"));
        if (params.containsKey("arguments") && !(params.get("arguments") instanceof Map<?, ?>))
            return error(200, id, -32602, "arguments must be an object");
        var arguments = Json.objectOrEmpty(params.get("arguments"));
        if (discovery != null) {
            try {
                switch (name) {
                    case McpDiscovery.SEARCH_TOOL -> { return toolResult(id, discovery.search(arguments)); }
                    case McpDiscovery.DESCRIBE_TOOL -> { return toolResult(id, discovery.describe(arguments)); }
                    case McpDiscovery.CALL_TOOL -> {
                        var target = discovery.parseCall(arguments);
                        if (!tools.containsKey(target.operation())) {
                            return toolError(id, "Unknown operation: " + target.operation() + ". Use search_operations to find valid operation names.");
                        }
                        return executeTool(id, target.operation(), target.arguments(), requestExecutor, diagnostics);
                    }
                    default -> { /* Fall through to direct compiled tool lookup for backward compatibility. */ }
                }
            } catch (IllegalArgumentException e) {
                return toolError(id, e.getMessage());
            }
        }
        return executeTool(id, name, arguments, requestExecutor, diagnostics);
    }

    private Reply executeTool(Object id, String name, Map<String, Object> arguments, McpExecutor requestExecutor, java.util.function.Consumer<SchemaDiagnostic> diagnostics) {
        var tool = tools.get(name);
        if (tool == null) return error(200, id, -32602, "Unknown tool: " + name);
        McpRequest request;
        try { request = tool.request(arguments, maxRequestBytes); }
        catch (IllegalArgumentException e) { return toolError(id, e.getMessage()); }
        try {
            var response = requestExecutor.execute(request);
            if (response.status() < 200 || response.status() >= 300) {
                int status = response.status();
                String detail = switch (status) {
                    case 401 -> "API authentication failed";
                    case 403 -> "API permission denied";
                    case 404 -> "API resource not found";
                    case 429 -> "API rate limit exceeded; retry later";
                    default -> "API returned HTTP " + status;
                };
                if (status == 400 || status == 409 || status == 422) {
                    var message = validationMessage(response);
                    if (message != null) detail += ": " + message;
                }
                return toolError(id, detail);
            }
            var body = response.rawBody();
            var mediaType = response.contentType().split(";", 2)[0].strip().toLowerCase(Locale.ROOT);
            Object value;
            if (body.length == 0) value = null;
            else if (mediaType.equals("application/json") || mediaType.endsWith("+json")) value = Json.parse(body);
            else if (mediaType.startsWith("text/")) value = new String(body, StandardCharsets.UTF_8);
            else value = Json.map("contentType", mediaType, "base64", Base64.getEncoder().encodeToString(body));
            var structured = Json.map("status", response.status(), "result", value);
            if (tool.outputSchema != null) {
                var diagnostic = SchemaCheck.diagnostic(structured, tool.outputSchema);
                if (diagnostic != null) {
                    try { diagnostics.accept(diagnostic); }
                    catch (RuntimeException ignored) { /* Observability must not change the protocol result. */ }
                    return toolError(id, "API response does not match the compiled output schema");
                }
            }
            return toolResult(id, structured, Math.max(256, body.length + (body.length >> 3) + 64));
        } catch (IllegalArgumentException e) {
            return toolError(id, "API request or response does not match the compiled contract");
        } catch (IOException e) {
            return toolError(id, "API request failed or exceeded its response/time limit");
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            return toolError(id, "Tool call cancelled");
        }
    }

    private static Map<String, Object> capabilities() { return Json.map("tools", Map.of()); }

    private static String validationMessage(McpResponse response) {
        var type = response.contentType().split(";", 2)[0].strip().toLowerCase(Locale.ROOT);
        if (!type.equals("application/json") && !type.endsWith("+json")) return null;
        try {
            var body = Json.object(Json.parse(response.rawBody()));
            for (var field : ERROR_FIELDS) {
                if (body.get(field) instanceof String value && !value.isBlank()) {
                    int end = Math.min(value.length(), 2048);
                    if (end < value.length() && Character.isHighSurrogate(value.charAt(end - 1))) end--;
                    return value.substring(0, end);
                }
            }
        } catch (IllegalArgumentException ignored) { }
        return null;
    }

    private static Reply toolResult(Object id, Object structured) {
        return toolResult(id, structured, 256);
    }

    private static Reply toolResult(Object id, Object structured, int capacityHint) {
        var text = Json.write(structured, capacityHint);
        var prefix = new StringBuilder(text.length() + text.length() / 4 + 128);
        prefix.append("{\"jsonrpc\":\"2.0\",\"id\":");
        Json.append(prefix, id);
        prefix.append(",\"result\":{\"resultType\":\"complete\",\"content\":[{\"type\":\"text\",\"text\":");
        Json.quote(prefix, text);
        prefix.append("}],\"structuredContent\":");
        return new Reply(200, prefix.toString().getBytes(StandardCharsets.UTF_8),
                text.getBytes(StandardCharsets.UTF_8), TOOL_RESULT_SUFFIX);
    }

    private static Reply toolError(Object id, String message) {
        return new Reply(200, Json.bytes(Json.map("jsonrpc", "2.0", "id", id, "result",
                Json.map("resultType", "complete", "content", List.of(Json.map("type", "text", "text", message)), "isError", true))), true, false);
    }

    private static Reply result(Object id, Object result) { return new Reply(200, Json.bytes(Json.map("jsonrpc", "2.0", "id", id, "result", result))); }

    static Reply error(int status, Object id, int code, String message) {
        return new Reply(status, Json.bytes(Json.map("jsonrpc", "2.0", "id", id, "error", Json.map("code", code, "message", message))), true, id == null);
    }

    private static Reply unsupported(Object id, String requested) {
        return new Reply(400, Json.bytes(Json.map("jsonrpc", "2.0", "id", id, "error", Json.map("code", -32022,
                "message", "Unsupported protocol version", "data", Json.map("supported", PROTOCOL_VERSIONS, "requested", requested)))), true, false);
    }

    private static String decodeHeader(String value) {
        if (value == null) return null;
        if (value.length() >= 11 && value.startsWith("=?base64?") && value.endsWith("?=")) {
            try { return new String(Base64.getDecoder().decode(value.substring(9, value.length() - 2)), StandardCharsets.UTF_8); }
            catch (IllegalArgumentException e) { return null; }
        }
        return value;
    }
}
