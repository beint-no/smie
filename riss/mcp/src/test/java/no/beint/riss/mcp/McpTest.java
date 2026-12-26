package no.beint.riss.mcp;

import com.sun.net.httpserver.HttpServer;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.Map;
import java.util.Random;
import java.util.Set;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;

public final class McpTest {
    private static int checks;
    private static final byte[] SPEC = """
            {
              "agentsapi": 1,
              "title": "Test API",
              "version": "v1",
              "schemas": {
                "Node": {
                  "type": "object",
                  "properties": {
                    "name": {
                      "type": "string"
                    },
                    "child": {
                      "$ref": "#/schemas/Node"
                    }
                  },
                  "required": [
                    "name"
                  ]
                }
              },
              "topics": {},
              "headers": {},
              "responses": {},
              "operations": {
                "getItem": {
                  "path": "/api/items/{id}",
                  "method": "GET",
                  "title": "Get item",
                  "topics": [],
                  "returns": {
                    "200": {
                      "description": "OK",
                      "content": {
                        "application/json": {
                          "schema": {
                            "$ref": "#/schemas/Node"
                          }
                        }
                      }
                    }
                  },
                  "inputs": {
                    "path": {
                      "id": {
                        "required": true,
                        "schema": {
                          "type": "string"
                        }
                      }
                    },
                    "query": {
                      "id": {
                        "schema": {
                          "type": "integer"
                        }
                      },
                      "q": {
                        "schema": {
                          "type": "string"
                        }
                      },
                      "tags": {
                        "schema": {
                          "type": "array",
                          "items": {
                            "type": "string"
                          }
                        }
                      },
                      "filter": {
                        "style": "deepObject",
                        "explode": true,
                        "schema": {
                          "type": "object",
                          "additionalProperties": {
                            "type": "string"
                          }
                        }
                      }
                    },
                    "header": {
                      "X-Tenant-Id": {
                        "schema": {
                          "type": "integer"
                        }
                      },
                      "Authorization": {
                        "required": true,
                        "schema": {
                          "type": "string"
                        }
                      }
                    }
                  }
                },
                "createItem": {
                  "path": "/api/items",
                  "method": "POST",
                  "title": "Create item",
                  "topics": [],
                  "returns": {
                    "201": {
                      "description": "Created",
                      "content": {
                        "application/json": {
                          "schema": {
                            "$ref": "#/schemas/Node"
                          }
                        }
                      }
                    }
                  },
                  "body": {
                    "required": true,
                    "content": {
                      "application/json": {
                        "schema": {
                          "$ref": "#/schemas/Node"
                        }
                      }
                    }
                  }
                }
              }
            }
            """.getBytes(StandardCharsets.UTF_8);

    public static void main(String[] args) throws Exception {
        json();
        schemaEquality();
        compiler();
        agentsApi();
        multipart();
        protocol();
        discoveryMode();
        pagingAndConcurrency();
        requestExecutors();
        http();
        stdio();
        System.out.println("Passed " + checks + " MCP checks (JDK only)");
    }

    private static void json() {
        for (var invalid : List.of("", "null null", "[1,]", "{\"a\":1,}", "{\"a\":null,\"a\":2}", "01", "+1", "1.", "1e", "NaN", "\"\\uD800\"", "\"\\uDC00\"", "\"\n\"", "\"abc\n\"", "\"abc\\uD800\"", "\"abc\uDC00\"", "[".repeat(100)))
            rejects(() -> Json.parse(invalid));
        equal(Json.parse("\"\""), "");
        equal(Json.parse("\"plain ascii\""), "plain ascii");
        equal(Json.parse("\"prefix\\nmiddle\\t\\\"end\\\"\""), "prefix\nmiddle\t\"end\"");
        equal(Json.write("prefix\nmiddle\t\"end\""), "\"prefix\\nmiddle\\t\\\"end\\\"\"");
        rejects(() -> Json.parse(new byte[]{(byte) 0xc0, (byte) 0xaf}));
        rejects(() -> Json.parse(new byte[]{'{', '"', 'a', '"', ':', '"', (byte) 0xff, '"', '}'}));
        equal(Json.parse("{\"ascii\":\"ok\",\"n\":42}".getBytes(StandardCharsets.UTF_8)), Json.parse("{\"ascii\":\"ok\",\"n\":42}"));
        equal(Json.parse("{\"no\":\"æøå\",\"emoji\":\"😀\"}".getBytes(StandardCharsets.UTF_8)), Json.parse("{\"no\":\"æøå\",\"emoji\":\"😀\"}"));
        rejects(() -> Json.parse("1e2147483647"));
        rejects(() -> Json.parse("\"\\uＦFFF\""));
        var value = Json.parse("{\"x\":[true,false,null,1.2e3,\"\\uD83D\\uDE00\",\"æ\"]}");
        equal(Json.parse(Json.bytes(value)), value);
        var random = new Random(781);
        for (int run = 0; run < 200; run++) {
            var string = new StringBuilder();
            for (int i = 0; i < 40; i++) {
                int point = random.nextInt(0x110000);
                if (point < 0xd800 || point > 0xdfff) string.appendCodePoint(point);
            }
            equal(Json.parse(Json.bytes(string.toString())), string.toString());
        }
    }

    private static void schemaEquality() {
        var expected = Json.parse("""
                {"values":[1,2.00],"extra":null}
                """);
        var equivalent = Json.parse("""
                {"extra":null,"values":[1.0,2]}
                """);
        for (var schema : List.of(Json.map("const", expected), Json.map("enum", List.of(expected)))) {
            SchemaCheck.validate(equivalent, schema);
            check(SchemaCheck.diagnostic(equivalent, schema) == null);
            rejects(() -> SchemaCheck.validate(Json.map("values", List.of(2, 1), "extra", null), schema));
            rejects(() -> SchemaCheck.validate(Json.map("values", List.of(1), "extra", null), schema));
            rejects(() -> SchemaCheck.validate(Json.map("values", List.of(1, 2), "other", null), schema));
            rejects(() -> SchemaCheck.validate(Json.map("values", List.of(1, 2), "extra", null, "other", null), schema));
        }
        var nullableString = Json.map("type", List.of("string", "null"), "minLength", 1, "maxLength", 2);
        SchemaCheck.validate(null, nullableString);
        SchemaCheck.validate("😀", nullableString);
        rejects(() -> SchemaCheck.validate("", nullableString));
        rejects(() -> SchemaCheck.validate("abc", nullableString));
        rejects(() -> SchemaCheck.validate(42, nullableString));
        var boundedNum = Json.map("type", "number", "exclusiveMinimum", 0, "maximum", 10);
        SchemaCheck.validate(10, boundedNum);
        rejects(() -> SchemaCheck.validate(0, boundedNum));
        rejects(() -> SchemaCheck.validate(11, boundedNum));
        var intSchema = Json.map("type", "integer");
        SchemaCheck.validate(42, intSchema);
        SchemaCheck.validate(42L, intSchema);
        SchemaCheck.validate(Json.parse("1.0"), intSchema);
        SchemaCheck.validate(Json.parse("1e3"), intSchema);
        rejects(() -> SchemaCheck.validate(Json.parse("1.5"), intSchema));
        var nestedSchema = Json.map("type", "object", "properties", Json.map(
                "items", Json.map("type", "array", "items", Json.map("type", "object",
                        "properties", Json.map("a/b~c", Json.map("type", "integer")),
                        "required", List.of("a/b~c")))));
        var ptrDiag = SchemaCheck.diagnostic(Json.parse("{\"items\":[{\"a/b~c\":1},{\"a/b~c\":\"bad\"}]}"), nestedSchema);
        equal(ptrDiag, new McpRuntime.SchemaDiagnostic("/items/1/a~1b~0c", "type", "integer", "string"));
        var reqDiag = SchemaCheck.diagnostic(Json.parse("{\"items\":[{}]}"), nestedSchema);
        equal(reqDiag, new McpRuntime.SchemaDiagnostic("/items/0/a~1b~0c", "required", "present", "missing"));
        var unionSchema = Json.map("type", "object", "properties", Json.map(
                "entry", Json.map("oneOf", List.of(
                        Json.map("type", "object", "properties", Json.map("nested", Json.map("type", "integer")), "required", List.of("nested")),
                        Json.map("type", "object", "properties", Json.map("nested", Json.map("type", "string")), "required", List.of("nested"))))));
        check(SchemaCheck.diagnostic(Json.parse("{\"entry\":{\"nested\":\"ok\"}}"), unionSchema) == null);
        var unionFail = SchemaCheck.diagnostic(Json.parse("{\"entry\":{\"nested\":true}}"), unionSchema);
        equal(unionFail, new McpRuntime.SchemaDiagnostic("/entry", "oneOf", "schema_constraint", "object"));
    }

    private static void requestExecutors() throws Exception {
        var runtime = new McpRuntime(McpCompiler.compile(SPEC).catalog(), _ -> {
            throw new AssertionError("Request-scoped call used the default executor");
        });
        var request = rpc("tools/call", Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1"))));
        try (var pool = Executors.newVirtualThreadPerTaskExecutor()) {
            var pending = new ArrayList<java.util.concurrent.Future<String>>();
            for (int i = 0; i < 100; i++) {
                var identity = "user-" + i;
                pending.add(pool.submit(() -> {
                    var reply = result(runtime.handle(request, Map.of(), _ ->
                            new McpResponse(200, "application/json", Json.bytes(Json.map("name", identity)))));
                    return Json.string(Json.object(Json.object(reply.get("structuredContent")).get("result")).get("name"));
                }));
            }
            for (int i = 0; i < pending.size(); i++) equal(pending.get(i).get(), "user-" + i);
        }
        equal(runtime.toolCount(), 2);
        check(!runtime.handle(rpc("initialize", Json.map("protocolVersion", "2025-11-25", "capabilities", Map.of(),
                "clientInfo", Json.map("name", "t", "version", "1"))), Map.of()).isError());
        check(!runtime.handle(rpc("ping", Map.of()), Map.of()).isError());
        check(!runtime.handle(rpc("tools/list", Map.of()), Map.of()).isError());
        check(!runtime.handle(Json.bytes(Json.map("jsonrpc", "2.0", "method", "notifications/initialized")), Map.of()).isError());
        var okCall = runtime.handle(request, Map.of(), _ -> new McpResponse(200, "application/json", Json.bytes(Json.map("name", "ok"))));
        check(!okCall.isError());
        var errCall = runtime.handle(request, Map.of(), _ -> new McpResponse(403, "application/json", Json.bytes(Json.map("detail", "denied"))));
        check(errCall.isError());
        var parseErr = runtime.handle("{".getBytes(StandardCharsets.UTF_8), Map.of("MCP-Protocol-Version", "2026-07-28"));
        check(parseErr.isError());
        check(!Json.object(Json.parse(parseErr.body())).containsKey("id"));
        var badVersion = runtime.handle(rpc("ping", Map.of()), Map.of("MCP-Protocol-Version", "1999-01-01"));
        check(badVersion.isError());
        var badMethod = runtime.handle(rpc("unknown/method", Map.of()), Map.of());
        check(badMethod.isError());
    }

    private static void agentsApi() {
        var source = """
                {"agentsapi":1,"title":"Example","version":"2","topics":{"Items":"Browse"},
                 "headers":{"X-Company":{"requiredFor":["user"],"schema":{"type":"integer"}}},
                 "schemas":{"Item":{"type":"object","properties":{"id":{"type":"string"}}}},
                 "responses":{"401":{"description":"Unauthorized"}},
                 "operations":{
                   "getItem":{"method":"GET","path":"/items/{id}","topics":["Items"],"keywords":["vare"],
                     "effects":["Reads cache"],"preconditions":["Select company"],"headers":["X-Company"],
                     "inputs":{"path":{"id":{"required":true,"schema":{"type":"string"}}}},
                     "returns":{"200":{"content":{"application/json":{"schema":{"$ref":"#/schemas/Item"}}}}},
                     "sharedResponses":["401"]},
                   "me":{"method":"GET","path":"/me","returns":{"204":{"description":"Empty"}}}
                 }}
                """;
        var bytes = source.getBytes(StandardCharsets.UTF_8);
        var api = new AgentsApi(bytes, "/agentsapi");
        check(!Json.object(Json.parse(api.overview())).containsKey("schemas"));
        equal(Json.object(Json.parse(api.topics())).get("Items"), "Browse");
        check(api.schema("Item").isPresent() && api.schema("missing").isEmpty());
        check(api.operation("missing").isEmpty());
        api.topics()[0] = 0;
        api.operation("me").orElseThrow()[0] = 0;
        api.schema("Item").orElseThrow()[0] = 0;
        equal(Json.object(Json.parse(api.topics())).get("Items"), "Browse");
        equal(Json.object(Json.parse(api.operation("me").orElseThrow())).get("id"), "me");
        equal(Json.object(Json.parse(api.schema("Item").orElseThrow())).get("type"), "object");

        var publishing = new AgentsApi("""
                {"agentsapi":1,"title":"Publishing","version":"1","schemas":{},"topics":{},"operations":{
                  "createAccount":{"method":"POST","path":"/accounts"},
                  "createPost":{"method":"POST","path":"/posts"},
                  "listPosts":{"method":"GET","path":"/posts"},
                  "getPost":{"method":"GET","path":"/posts/{id}"}
                }}
                """.getBytes(StandardCharsets.UTF_8), "/agentsapi");
        var postRows = Json.list(Json.object(Json.parse(publishing.search("post", 0))).get("rows"));
        equal(postRows.stream().map(r -> Json.list(r).getFirst()).toList(), List.of("createPost", "getPost", "listPosts", "createAccount"));
        var createRows = Json.list(Json.object(Json.parse(publishing.search("create post", 0))).get("rows"));
        equal(Json.list(createRows.getFirst()).getFirst(), "createPost");
        var routeRows = Json.list(Json.object(Json.parse(publishing.search("GET /posts", 0))).get("rows"));
        equal(routeRows.stream().map(r -> Json.list(r).getFirst()).toList(), List.of("listPosts", "getPost"));
        equal(Json.list(Json.object(Json.parse(publishing.search("delete /posts", 0))).get("rows")), List.of());

        var hierarchy = new AgentsApi("""
                {"agentsapi":1,"title":"Shop","version":"1","schemas":{},"topics":{},"operations":{
                  "collectionCase_list":{"method":"GET","path":"/api/invoices/{id}/collection-case/documents","title":"List collection documents","topics":["Debt collection"]},
                  "invoice_list":{"method":"GET","path":"/api/invoices","title":"List invoices","topics":["Invoices"]},
                  "order_create":{"method":"POST","path":"/api/orders","title":"Create order for invoice","topics":["Orders"]}
                }}
                """.getBytes(StandardCharsets.UTF_8), "/agentsapi", "/mcp");
        equal(Json.object(Json.parse(hierarchy.overview())).get("mcp"), "/mcp");
        check(!Json.object(Json.parse(publishing.overview())).containsKey("mcp"));
        var invoiceRows = Json.list(Json.object(Json.parse(hierarchy.search("invoice", 0))).get("rows"));
        equal(invoiceRows.stream().map(r -> Json.list(r).getFirst()).toList(),
                List.of("invoice_list", "collectionCase_list", "order_create"));

        var unsorted = Json.object(Json.parse(bytes));
        var cards = Json.object(unsorted.get("operations"));
        cards.clear();
        for (int i = 16; i >= 1; i--) cards.put("item" + (100 + i), Json.map("method", "GET", "path", "/items/" + i));
        var many = new AgentsApi(Json.bytes(unsorted), "/agentsapi");
        for (var query : List.of("", "  ", "get")) {
            var first = Json.object(Json.parse(many.search(query, 0)));
            equal(Json.list(first.get("rows")).size(), 15);
            equal(Json.list(Json.list(first.get("rows")).getFirst()).getFirst(), "item101");
            equal(first.get("nextOffset").toString(), "15");
            var last = Json.object(Json.parse(many.search(query, 15)));
            equal(Json.list(last.get("rows")), List.of(List.of("item116", "GET", "/items/16", "", List.of())));
            check(!last.containsKey("nextOffset"));
        }
        check(!Json.object(Json.parse(api.operation("me").orElseThrow())).containsKey("headers"));
        var page = Json.object(Json.parse(api.search("GET VaRe", 0)));
        equal(Json.list(page.get("rows")), List.of(List.of("getItem", "GET", "/items/{id}", "", List.of("Reads cache"))));
        equal(Json.list(Json.object(Json.parse(api.search("", Integer.MAX_VALUE))).get("rows")), List.of());
        rejects(() -> api.search("a".repeat(257), 0));
        rejects(() -> api.search("", -1));
        rejects(() -> McpCompiler.compile(source.replace("agentsapi\":1", "agentsapi\":2").getBytes(StandardCharsets.UTF_8)));
        var scoped = Json.object(Json.parse(bytes));
        var operations = Json.object(scoped.get("operations"));
        Json.object(operations.get("getItem")).put("scopes", List.of("company", "workspace"));
        Json.object(operations.get("me")).put("scopes", List.of("global"));
        Json.object(operations.get("me")).put("topics", List.of("Items", "Identity"));
        var index = new AgentsApi(Json.bytes(scoped), "/agentsapi");
        var expected = Map.of("global", List.of("Identity", "Items"), "company", List.of("Items"), "workspace", List.of("Items"));
        equal(Json.object(Json.parse(index.overview())).get("topics"), expected);
        var selected = Json.object(Json.parse(index.search("vare", 0, "Items", "company")));
        equal(selected.get("topicDescription"), "Browse");
        equal(Json.list(selected.get("rows")), List.of(List.of("getItem", "GET", "/items/{id}", "",
                List.of("Reads cache"), List.of("company", "workspace"))));
        equal(Json.list(Json.object(Json.parse(index.search("vare", 0, "Items", "global"))).get("rows")), List.of());
        equal(Json.list(Json.object(Json.parse(index.search("", 0, "Item", "company"))).get("rows")), List.of());
        equal(Json.list(Json.object(Json.parse(index.search("", 1, "Items", ""))).get("rows")).size(), 1);
        var scopedCatalog = Json.object(Json.parse(McpCompiler.compile(Json.bytes(scoped)).catalog()));
        var scopedTools = new java.util.TreeMap<String, CompiledTool>();
        for (var raw : Json.list(scopedCatalog.get("tools"))) {
            var item = new CompiledTool(raw);
            scopedTools.put(item.name, item);
        }
        var scopedDiscovery = new McpDiscovery(scopedTools, scopedCatalog.get("tags"));
        equal(scopedDiscovery.search(Map.of()).get("topics"), expected);
        equal(scopedTools.get("getItem").definition.get("annotations"),
                Map.of("readOnlyHint", true, "destructiveHint", false, "idempotentHint", true));
        equal(scopedDiscovery.search(Json.map("scope", "company", "tag", "Items")).get("topicDescription"), "Browse");
        equal(scopedDiscovery.search(Json.map("scope", "global")).get("totalMatches"), 1);
        equal(scopedDiscovery.search(Json.map("scope", "global", "query", "vare")).get("totalMatches"), 0);
        var compiled = McpCompiler.compile(bytes, Set.of("getItem"), true);
        equal(compiled.tools(), 1);
        var tool = new CompiledTool(Json.list(Json.object(Json.parse(compiled.catalog())).get("tools")).getFirst());
        var request = tool.request(Json.map("path", Json.map("id", "a"), "headers", Json.map("X-Company", 42)), 1024);
        equal(request.path(), "/items/a");
        equal(request.headers().get("X-Company"), "42");
        check(Json.object(Json.object(tool.definition.get("outputSchema")).get("$defs")).containsKey("Item"));
        var discovery = new McpDiscovery(Map.of(tool.name, tool), List.of());
        equal(discovery.search(Json.map("query", "vare")).get("totalMatches"), 1);
        var described = Json.list(discovery.describe(Json.map("operation", "getItem")).get("operations"));
        equal(Json.object(Json.object(described.getFirst()).get("guidance")).get("effects"), List.of("Reads cache"));
    }

    private static void compiler() {
        rejects(() -> McpCompiler.compile(Json.bytes(Json.map("paths", Map.of()))));
        var compiled = McpCompiler.compile(SPEC);
        equal(compiled.tools(), 2);
        equal(compiled.excluded(), List.of());
        check(Arrays.equals(compiled.catalog(), McpCompiler.compile(SPEC).catalog()));
        check(!new String(compiled.catalog(), StandardCharsets.UTF_8).contains("#/schemas/"));
        check(!new String(compiled.catalog(), StandardCharsets.UTF_8).contains("Authorization"));
        equal(McpCompiler.compile(SPEC, Set.of(), true).tools(), 1);
        equal(McpCompiler.compile(SPEC, Set.of("createItem"), false).tools(), 1);
        rejects(() -> McpCompiler.compile(SPEC, Set.of("missing"), false));
        var source = new String(SPEC, StandardCharsets.UTF_8);
        rejects(() -> McpCompiler.compile(source.replace("#/schemas/Node", "https://example.com/schema").getBytes(StandardCharsets.UTF_8)));
        rejects(() -> McpCompiler.compile(source.replace("/api/items/{id}", "//other/items/{id}").getBytes(StandardCharsets.UTF_8)));
        var regexPath = source.replace("/api/items/{id}", "/api/items/{id:[0-9]{1,9}}");
        var regexCatalog = new String(McpCompiler.compile(regexPath.getBytes(StandardCharsets.UTF_8)).catalog(), StandardCharsets.UTF_8);
        check(regexCatalog.contains("/api/items/{id}"));
        var literal = Json.object(Json.parse(SPEC));
        var node = Json.object(Json.object(literal.get("schemas")).get("Node"));
        Json.object(node.get("properties")).put("$ref", Json.map("type", "string"));
        node.put("examples", List.of(Json.map("$ref", "literal value")));
        var literalCatalog = new String(McpCompiler.compile(Json.bytes(literal)).catalog(), StandardCharsets.UTF_8);
        check(literalCatalog.contains("\"$ref\":\"literal value\""));
        check(literalCatalog.contains("\"$ref\":{\"type\":\"string\"}"));
        var minimal = """
                {"agentsapi":1,"title":"Minimal","version":"1","schemas":{},"topics":{},"operations":{
                  "triggerJob":{"method":"POST","path":"/jobs","x-mcp-annotations":{"readOnlyHint":true,"idempotentHint":true,"openWorldHint":false}}
                }}
                """.getBytes(StandardCharsets.UTF_8);
        var minimalCompiled = McpCompiler.compile(minimal);
        equal(minimalCompiled.tools(), 1);
        var minimalTool = new CompiledTool(Json.list(Json.object(Json.parse(minimalCompiled.catalog())).get("tools")).getFirst());
        equal(minimalTool.definition.get("annotations"), Map.of("readOnlyHint", true, "idempotentHint", true, "openWorldHint", false));
    }

    private static void protocol() {
        var captured = new AtomicReference<McpRequest>();
        var calls = new AtomicInteger();
        var runtime = new McpRuntime(McpCompiler.compile(SPEC).catalog(), request -> {
            captured.set(request);
            calls.incrementAndGet();
            return new McpResponse(200, "application/json", Json.bytes(Json.map("name", "test")));
        });
        check(!McpRuntime.version().isBlank());
        var listReply = runtime.handle(rpc("tools/list", Map.of()), null);
        var streamed = new java.io.ByteArrayOutputStream();
        try { listReply.writeTo(streamed); } catch (IOException e) { throw new AssertionError(e); }
        equal(listReply.size(), listReply.body().length);
        check(Arrays.equals(listReply.body(), streamed.toByteArray()));
        var initialized = result(runtime.handle(rpc("initialize", Json.map("protocolVersion", "2025-11-25", "capabilities", Map.of(), "clientInfo", Json.map("name", "test", "version", "1"))), Map.of()));
        equal(initialized.get("protocolVersion"), "2025-11-25");
        for (var version : McpRuntime.PROTOCOL_VERSIONS) {
            var params = version.equals("2026-07-28") ? modern(Map.of()) : Map.<String, Object>of();
            equal(runtime.handle(rpc("tools/list", params), Map.of("MCP-Protocol-Version", version, "Mcp-Method", "tools/list")).status(), 200);
        }
        var discovered = result(runtime.handle(rpc("server/discover", modern(Map.of())), modernHeaders("server/discover", null)));
        equal(discovered.get("supportedVersions"), McpRuntime.PROTOCOL_VERSIONS);
        equal(discovered.get("resultType"), "complete");
        equal(code(runtime.handle(rpc("ping", Map.of()), Map.of("MCP-Protocol-Version", "unknown"))), -32022);
        equal(code(runtime.handle(rpc("tools/list", modern(Map.of())), Map.of("MCP-Protocol-Version", "2026-07-28", "Mcp-Method", "tools/call"))), -32020);
        equal(code(runtime.handle(rpc("tools/list", modern(Map.of())), Map.of("MCP-Protocol-Version", "2025-11-25"))), -32020);
        equal(code(runtime.handle(rpc("tools/list", Json.map("_meta", null)), Map.of())), -32602);
        equal(code(runtime.handle("[]".getBytes(StandardCharsets.UTF_8), null)), -32600);
        equal(code(runtime.handle("{".getBytes(StandardCharsets.UTF_8), null)), -32700);
        check(!Json.object(Json.parse(runtime.handle("{".getBytes(StandardCharsets.UTF_8), modernHeaders("tools/list", null)).body())).containsKey("id"));
        check(Json.object(Json.parse(runtime.handle("{".getBytes(StandardCharsets.UTF_8), null).body())).containsKey("id"));
        equal(code(runtime.handle(rpc("missing", Map.of()), null)), -32601);
        equal(code(runtime.handle(rpc("tools/call", Json.map("name", "missing")), null)), -32602);
        equal(code(runtime.handle(Json.bytes(Json.map("jsonrpc", "2.0", "method", "tools/call", "params", Json.map("name", "createItem"))), null)), -32600);
        equal(calls.get(), 0);
        equal(runtime.handle(Json.bytes(Json.map("jsonrpc", "2.0", "method", "notifications/initialized")), null).status(), 202);
        var arguments = Json.map("path", Json.map("id", "a/b?c#d"), "query", Json.map("id", 42, "q", "æ & = +", "tags", List.of("a,b", "c d"), "filter", Json.map("x", "a&b")), "headers", Json.map("X-Tenant-Id", 7));
        var called = result(runtime.handle(rpc("tools/call", Json.map("name", "getItem", "arguments", arguments)), null));
        equal(called.get("isError"), false);
        equal(captured.get().path(), "/api/items/a%2Fb%3Fc%23d?id=42&q=%C3%A6%20%26%20%3D%20%2B&tags=a%2Cb&tags=c%20d&filter%5Bx%5D=a%26b");
        equal(captured.get().headers(), Map.of("X-Tenant-Id", "7"));
        equal(Json.object(called.get("structuredContent")).get("result"), Json.map("name", "test"));
        for (var invalid : List.of(Json.map(), Json.map("path", Json.map("id", "..")), Json.map("path", Json.map("id", "a"), "headers", Json.map("Authorization", "secret")), Json.map("path", Json.map("id", "a"), "query", Json.map("id", "bad")))) {
            equal(result(runtime.handle(rpc("tools/call", Json.map("name", "getItem", "arguments", invalid)), null)).get("isError"), true);
        }
        equal(calls.get(), 1);
        var body = Json.map("name", "root", "child", Json.map("name", "child"));
        equal(result(runtime.handle(rpc("tools/call", Json.map("name", "createItem", "arguments", Json.map("body", body))), null)).get("isError"), false);
        equal(Json.parse(captured.get().body()), body);
        equal(captured.get().headers().get("Content-Type"), "application/json");
        equal(result(runtime.handle(rpc("tools/call", Json.map("name", "createItem", "arguments", Json.map("body", Json.map("child", body)))), null)).get("isError"), true);
        var denied = new McpRuntime(McpCompiler.compile(SPEC).catalog(), _ -> new McpResponse(403, "text/html", "private debug detail".getBytes(StandardCharsets.UTF_8)));
        var denial = denied.handle(rpc("tools/call", Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1")))), null);
        equal(result(denial).get("isError"), true);
        check(!new String(denial.body(), StandardCharsets.UTF_8).contains("private debug detail"));
        var validation = new McpRuntime(McpCompiler.compile(SPEC).catalog(), _ -> new McpResponse(422, "application/problem+json", Json.bytes(Json.map("detail", "Customer is archived", "stackTrace", "private stack"))));
        var invalidCall = validation.handle(rpc("tools/call", Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1")))), null);
        check(new String(invalidCall.body(), StandardCharsets.UTF_8).contains("Customer is archived"));
        check(!new String(invalidCall.body(), StandardCharsets.UTF_8).contains("private stack"));
        equal(code(runtime.handle(rpc("tools/call", modern(Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1"))))),
                modernHeaders("tools/call", "=?base64?="))), -32020);
        equal(runtime.handle(rpc("tools/call", modern(Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1"))))),
                modernHeaders("tools/call", "=?base64?Z2V0SXRlbQ==?=")).status(), 200);
        var nullHeader = new java.util.HashMap<String, String>();
        nullHeader.put("MCP-Protocol-Version", null);
        equal(runtime.handle(rpc("ping", Map.of()), nullHeader).status(), 200);
        var longDetail = "a".repeat(2047) + "😀trailing";
        var surrogateValidation = new McpRuntime(McpCompiler.compile(SPEC).catalog(), _ -> new McpResponse(422, "application/problem+json", Json.bytes(Json.map("detail", longDetail))));
        var surrogateReply = surrogateValidation.handle(rpc("tools/call", Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1")))), null);
        equal(result(surrogateReply).get("isError"), true);
        check(Json.string(Json.object(Json.list(result(surrogateReply).get("content")).getFirst()).get("text")).endsWith("a".repeat(2047)));
    }

    private static void multipart() {
        var spec = Json.object(Json.parse(SPEC));
        var schema = Json.map("type", "object", "properties", Json.map("request", Json.map("$ref", "#/schemas/Node"),
                "files", Json.map("type", "array", "items", Json.map("type", "string", "format", "binary"))), "required", List.of("request", "files"));
        var operation = Json.object(Json.object(spec.get("operations")).get("createItem"));
        operation.put("body", Json.map("required", true, "content", Json.map("multipart/form-data", Json.map("schema", schema))));
        var captured = new AtomicReference<McpRequest>();
        var runtime = new McpRuntime(McpCompiler.compile(Json.bytes(spec)).catalog(), request -> {
            captured.set(request);
            return new McpResponse(201, "application/json", Json.bytes(Json.map("name", "created")));
        });
        var file = Json.map("filename", "a\"b.txt", "base64", "aGVsbG8=", "contentType", "text/plain");
        var body = Json.map("request", Json.map("name", "root"), "files", List.of(file, file));
        var reply = result(runtime.handle(rpc("tools/call", Json.map("name", "createItem", "arguments", Json.map("body", body))), null));
        equal(reply.get("isError"), false);
        check(captured.get().headers().get("Content-Type").startsWith("multipart/form-data; boundary=riss-"));
        var text = new String(captured.get().body(), StandardCharsets.UTF_8);
        check(text.contains("name=\"request\"\r\nContent-Type: application/json\r\n\r\n{\"name\":\"root\"}"));
        check(text.contains("filename=\"a%22b.txt\""));
        equal(text.split("hello", -1).length, 3);
        file.put("filename", "injected\r\nHeader: bad");
        equal(result(runtime.handle(rpc("tools/call", Json.map("name", "createItem", "arguments", Json.map("body", body))), null)).get("isError"), true);
        file.put("filename", "file");
        file.put("base64", "invalid!");
        equal(result(runtime.handle(rpc("tools/call", Json.map("name", "createItem", "arguments", Json.map("body", body))), null)).get("isError"), true);

        var dtoSpec = Json.object(Json.parse(SPEC));
        var dtoSchema = Json.map("type", "object", "properties", Json.map(
                "optionalNode", Json.map("anyOf", List.of(Json.map("$ref", "#/schemas/Node"), Json.map("type", "null"))),
                "sealedNode", Json.map("oneOf", List.of(
                        Json.map("$ref", "#/schemas/Node"),
                        Json.map("type", "object", "properties", Json.map("label", Json.map("type", "string")), "required", List.of("label")))),
                "note", Json.map("type", List.of("string", "null"))),
                "required", List.of("sealedNode"));
        Json.object(Json.object(dtoSpec.get("operations")).get("createItem"))
                .put("body", Json.map("required", true, "content", Json.map("multipart/form-data", Json.map("schema", dtoSchema))));
        var dtoCaptured = new AtomicReference<McpRequest>();
        var dtoRuntime = new McpRuntime(McpCompiler.compile(Json.bytes(dtoSpec)).catalog(), request -> {
            dtoCaptured.set(request);
            return new McpResponse(201, "application/json", Json.bytes(Json.map("name", "created")));
        });
        var dtoBody = Json.map("optionalNode", Json.map("name", "opt"), "sealedNode", Json.map("label", "alt"), "note", "hi");
        equal(result(dtoRuntime.handle(rpc("tools/call", Json.map("name", "createItem", "arguments", Json.map("body", dtoBody))), null)).get("isError"), false);
        var dtoText = new String(dtoCaptured.get().body(), StandardCharsets.UTF_8);
        check(dtoText.contains("name=\"optionalNode\"\r\nContent-Type: application/json\r\n\r\n{\"name\":\"opt\"}"));
        check(dtoText.contains("name=\"sealedNode\"\r\nContent-Type: application/json\r\n\r\n{\"label\":\"alt\"}"));
        check(dtoText.contains("name=\"note\"\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nhi"));
        var nullDtoBody = Json.map("optionalNode", null, "sealedNode", Json.map("name", "ok"));
        equal(result(dtoRuntime.handle(rpc("tools/call", Json.map("name", "createItem", "arguments", Json.map("body", nullDtoBody))), null)).get("isError"), false);
        check(!new String(dtoCaptured.get().body(), StandardCharsets.UTF_8).contains("name=\"optionalNode\""));
    }

    private static void discoveryMode() {
        var spec = Json.object(Json.parse(SPEC));
        spec.put("topics", Json.map("Items", "Manage catalog items"));
        Json.object(spec.get("operations")).values().forEach(card -> Json.object(card).put("topics", List.of("Items")));
        var catalog = McpCompiler.compile(Json.bytes(spec)).catalog();
        var captured = new AtomicReference<McpRequest>();
        var runtime = new McpRuntime(catalog, request -> {
            captured.set(request);
            return new McpResponse(200, "application/json", Json.bytes(Json.map("name", "found")));
        }, McpRuntime.Mode.DISCOVERY);
        equal(runtime.mode(), McpRuntime.Mode.DISCOVERY);
        equal(runtime.toolCount(), 2);

        // Legacy tools/list omits 2026-07-28 draft fields and exposes only the 3 discovery tools.
        var legacyList = result(runtime.handle(rpc("tools/list", Map.of()), Map.of("MCP-Protocol-Version", "2025-11-25")));
        check(!legacyList.containsKey("resultType"));
        var listedTools = Json.list(legacyList.get("tools"));
        equal(listedTools.size(), 3);
        equal(listedTools.stream().map(t -> Json.string(Json.object(t).get("name"))).toList(),
                List.of("search_operations", "describe_operation", "call_operation"));

        // 2026-07-28 tools/list includes resultType and cache hints.
        var modernList = result(runtime.handle(rpc("tools/list", modern(Map.of())), modernHeaders("tools/list", null)));
        equal(modernList.get("resultType"), "complete");
        equal(Json.list(modernList.get("tools")).size(), 3);

        // Empty search lists tags and total operation count.
        var tagReply = result(runtime.handle(rpc("tools/call", Json.map("name", "search_operations", "arguments", Map.of())), null));
        equal(tagReply.get("isError"), false);
        var tagContent = Json.object(tagReply.get("structuredContent"));
        equal(tagContent.get("totalOperations"), java.math.BigDecimal.valueOf(2));
        equal(Json.list(tagContent.get("tags")).size(), 1);
        equal(Json.object(Json.list(tagContent.get("tags")).getFirst()).get("description"), "Manage catalog items");

        // Keyword + method search finds getItem.
        var searchReply = result(runtime.handle(rpc("tools/call", Json.map("name", "search_operations",
                "arguments", Json.map("query", "item", "method", "GET"))), null));
        var ops = Json.list(Json.object(searchReply.get("structuredContent")).get("operations"));
        equal(ops.size(), 1);
        equal(Json.object(ops.getFirst()).get("operation"), "getItem");

        // describe_operation returns inputSchema and outputSchema.
        var descReply = result(runtime.handle(rpc("tools/call", Json.map("name", "describe_operation",
                "arguments", Json.map("operation", "getItem"))), null));
        equal(descReply.get("isError"), false);
        var described = Json.list(Json.object(descReply.get("structuredContent")).get("operations"));
        equal(described.size(), 1);
        check(Json.object(described.getFirst()).containsKey("inputSchema"));
        check(Json.object(described.getFirst()).containsKey("outputSchema"));

        // Unknown operation in describe_operation or call_operation returns isError=true.
        equal(result(runtime.handle(rpc("tools/call", Json.map("name", "describe_operation",
                "arguments", Json.map("operation", "nope"))), null)).get("isError"), true);
        equal(result(runtime.handle(rpc("tools/call", Json.map("name", "call_operation",
                "arguments", Json.map("operation", "nope"))), null)).get("isError"), true);

        // call_operation executes the compiled tool with full validation.
        var callReply = result(runtime.handle(rpc("tools/call", Json.map("name", "call_operation",
                "arguments", Json.map("operation", "getItem", "arguments", Json.map("path", Json.map("id", "42"))))), null));
        equal(callReply.get("isError"), false);
        equal(captured.get().path(), "/api/items/42");
        equal(Json.object(Json.object(callReply.get("structuredContent")).get("result")).get("name"), "found");

        // Direct tool call still works as backward-compatible fallback.
        var directReply = result(runtime.handle(rpc("tools/call", Json.map("name", "getItem",
                "arguments", Json.map("path", Json.map("id", "99")))), null));
        equal(directReply.get("isError"), false);
        equal(captured.get().path(), "/api/items/99");

        // Offsets above Integer.MAX_VALUE must not overflow into negative indices or wrap to page 0.
        for (var hugeOffset : List.of(2147483648L, 4294967296L)) {
            var hugeReply = result(runtime.handle(rpc("tools/call", Json.map("name", "search_operations",
                    "arguments", Json.map("query", "item", "offset", hugeOffset))), null));
            equal(hugeReply.get("isError"), false);
            var hugeContent = Json.object(hugeReply.get("structuredContent"));
            equal(Json.list(hugeContent.get("operations")), List.of());
            equal(hugeContent.get("offset"), java.math.BigDecimal.valueOf(hugeOffset));
        }
    }

    private static void pagingAndConcurrency() throws Exception {
        var spec = Json.object(Json.parse(SPEC));
        var operations = Json.object(spec.get("operations"));
        var template = Json.object(operations.get("createItem"));
        for (int i = 0; i < 80; i++) {
            var operation = Json.object(Json.parse(Json.bytes(template)));
            operation.put("path", "/api/items/" + i);
            operations.put("create_" + i, operation);
        }
        var runtime = new McpRuntime(McpCompiler.compile(Json.bytes(spec)).catalog(), _ -> { throw new AssertionError("Discovery invoked API"); });
        var names = new ArrayList<>();
        Map<String, Object> params = Map.of();
        do {
            var page = result(runtime.handle(rpc("tools/list", params), null));
            Json.list(page.get("tools")).forEach(tool -> names.add(Json.object(tool).get("name")));
            params = page.containsKey("nextCursor") ? Json.map("cursor", page.get("nextCursor")) : null;
        } while (params != null);
        equal(names.size(), 82);
        equal(Set.copyOf(names).size(), 82);
        equal(code(runtime.handle(rpc("tools/list", Json.map("cursor", "bad")), null)), -32602);
        try (var pool = Executors.newVirtualThreadPerTaskExecutor()) {
            var pending = new ArrayList<java.util.concurrent.Future<McpRuntime.Reply>>();
            for (int i = 0; i < 100; i++) pending.add(pool.submit(() -> runtime.handle(rpc("tools/list", Map.of()), null)));
            for (var future : pending) equal(future.get().status(), 200);
        }
    }

    private static void http() throws Exception {
        rejects(() -> new HttpApiExecutor(URI.create("/relative"), Map.of()));
        var captured = new AtomicReference<Map<String, String>>();
        var backend = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        var backendWorkers = Executors.newVirtualThreadPerTaskExecutor();
        backend.setExecutor(backendWorkers);
        backend.createContext("/api/items", exchange -> {
            try (exchange) {
                captured.set(Json.map(
                        "authorization", exchange.getRequestHeaders().getFirst("Authorization"),
                        "tenant", exchange.getRequestHeaders().getFirst("X-Tenant-Id"),
                        "accept", exchange.getRequestHeaders().getFirst("Accept"))
                        .entrySet().stream().collect(java.util.stream.Collectors.toMap(Map.Entry::getKey, entry -> String.valueOf(entry.getValue()))));
                int status = exchange.getRequestURI().getPath().endsWith("redirect") ? 302 : 200;
                exchange.getResponseHeaders().set("Location", "http://127.0.0.1:1/never-follow");
                exchange.getResponseHeaders().set("Content-Type", "application/json");
                var body = Json.bytes(Json.map("name", "served"));
                exchange.sendResponseHeaders(status, body.length);
                exchange.getResponseBody().write(body);
            }
        });
        backend.createContext("/large", exchange -> {
            try (exchange) { var body = new byte[4096]; exchange.sendResponseHeaders(200, body.length); exchange.getResponseBody().write(body); }
        });
        backend.createContext("/slow", exchange -> {
            try (exchange) { try { Thread.sleep(1000); } catch (InterruptedException e) { Thread.currentThread().interrupt(); } }
        });
        backend.start();
        URI upstream = URI.create("http://127.0.0.1:" + backend.getAddress().getPort());
        try (var executor = new HttpApiExecutor(upstream, Map.of("Authorization", "Bearer upstream-secret"));
             var client = HttpClient.newHttpClient();
             var server = new McpServer(new McpRuntime(McpCompiler.compile(SPEC).catalog(), executor), new InetSocketAddress("127.0.0.1", 0), "mcp-secret", Set.of("https://trusted.example"))) {
            server.start();
            var uri = URI.create("http://127.0.0.1:" + server.address().getPort() + "/mcp");
            var call = rpc("tools/call", Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1"), "headers", Json.map("X-Tenant-Id", 9))));
            var reply = client.send(post(uri, call).build(), HttpResponse.BodyHandlers.ofByteArray());
            equal(reply.statusCode(), 200);
            equal(Json.object(Json.object(Json.parse(reply.body())).get("result")).get("isError"), false);
            equal(captured.get(), Map.of(
                    "authorization", "Bearer upstream-secret",
                    "tenant", "9",
                    "accept", "application/json, application/problem+json, */*;q=0.8"));
            equal(client.send(post(uri, call).setHeader("Authorization", "Bearer wrong").build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 401);
            equal(client.send(post(uri, call).setHeader("Authorization", "bearer mcp-secret").build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 200);
            equal(client.send(post(uri, call).header("Origin", "https://evil.example").build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 403);
            equal(client.send(post(uri, call).setHeader("Content-Type", "text/plain").build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 415);
            equal(client.send(post(uri, call).setHeader("Accept", "text/html").build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 406);
            equal(client.send(post(uri, call).setHeader("Accept", "application/json;q=0, text/event-stream").build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 406);
            equal(client.send(post(uri, call).GET().build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 405);
            equal(client.send(post(URI.create(uri + "/extra"), call).build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 404);
            equal(client.send(post(uri, new byte[McpRuntime.MAX_REQUEST_BYTES + 1]).build(), HttpResponse.BodyHandlers.discarding()).statusCode(), 413);
            equal(executor.execute(new McpRequest("GET", "/api/items/redirect", Map.of(), new byte[0])).status(), 302);
            try (var limited = new HttpApiExecutor(upstream, Map.of(), Duration.ofMillis(150), 100)) {
                rejectsIo(() -> limited.execute(new McpRequest("GET", "/large", Map.of(), new byte[0])));
                rejectsIo(() -> limited.execute(new McpRequest("GET", "/slow", Map.of(), new byte[0])));
            }
        } finally { backend.stop(0); backendWorkers.shutdownNow(); }
    }

    private static HttpRequest.Builder post(URI uri, byte[] body) {
        return HttpRequest.newBuilder(uri).timeout(Duration.ofSeconds(5)).header("Authorization", "Bearer mcp-secret")
                .header("Content-Type", "application/json").header("Accept", "application/json, text/event-stream")
                .header("MCP-Protocol-Version", "2025-11-25").POST(HttpRequest.BodyPublishers.ofByteArray(body));
    }

    private static void stdio() throws Exception {
        var started = new java.util.concurrent.CountDownLatch(1);
        var cancelled = new java.util.concurrent.CountDownLatch(1);
        var runtime = new McpRuntime(McpCompiler.compile(SPEC).catalog(), _ -> {
            started.countDown();
            try { new java.util.concurrent.CountDownLatch(1).await(); }
            catch (InterruptedException e) { cancelled.countDown(); throw e; }
            throw new AssertionError("Expected cancellation");
        });
        try (var input = new java.io.PipedInputStream(); var client = new java.io.PipedOutputStream(input);
             var replies = new java.io.PipedInputStream(); var output = new java.io.PipedOutputStream(replies);
             var pool = Executors.newVirtualThreadPerTaskExecutor()) {
            var serving = pool.submit(() -> { McpStdio.serve(runtime, input, output); return null; });
            client.write(rpc("tools/call", Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1")))));
            client.write('\n'); client.flush();
            check(started.await(3, java.util.concurrent.TimeUnit.SECONDS));
            client.write(Json.bytes(Json.map("jsonrpc", "2.0", "method", "notifications/cancelled", "params", Json.map("requestId", "test"))));
            client.write('\n'); client.flush();
            check(cancelled.await(3, java.util.concurrent.TimeUnit.SECONDS));
            client.write(Json.bytes(Json.map("jsonrpc", "2.0", "id", "ping", "method", "ping")));
            client.write('\n'); client.flush();
            var read = pool.submit(() -> new java.io.BufferedReader(new java.io.InputStreamReader(replies, StandardCharsets.UTF_8)).readLine());
            equal(Json.object(Json.parse(read.get(3, java.util.concurrent.TimeUnit.SECONDS))).get("id"), "ping");
            client.close();
            serving.get(3, java.util.concurrent.TimeUnit.SECONDS);
        }
        var batchOut = new java.io.ByteArrayOutputStream();
        var batchIn = ("{bad\n[]\n"
                + Json.write(Json.map("jsonrpc", "2.0", "method", "notifications/initialized")) + "\n"
                + Json.write(Json.map("jsonrpc", "2.0", "id", "ok", "method", "ping")) + "\n")
                .getBytes(StandardCharsets.UTF_8);
        McpStdio.serve(runtime, new java.io.ByteArrayInputStream(batchIn), batchOut);
        var batchLines = batchOut.toString(StandardCharsets.UTF_8).strip().split("\n");
        equal(batchLines.length, 3);
        equal(((Number) Json.object(Json.object(Json.parse(batchLines[0])).get("error")).get("code")).intValue(), -32700);
        equal(((Number) Json.object(Json.object(Json.parse(batchLines[1])).get("error")).get("code")).intValue(), -32600);
        equal(Json.object(Json.parse(batchLines[2])).get("id"), "ok");

        // Duplicate in-flight request id on 2026-07-28 omits "id" in the error response.
        var dupStarted = new java.util.concurrent.CountDownLatch(1);
        var dupCancelled = new java.util.concurrent.CountDownLatch(1);
        var dupRuntime = new McpRuntime(McpCompiler.compile(SPEC).catalog(), _ -> {
            dupStarted.countDown();
            try { new java.util.concurrent.CountDownLatch(1).await(); }
            catch (InterruptedException e) { dupCancelled.countDown(); throw e; }
            throw new AssertionError("Expected cancellation");
        });
        Map<String, Object> dupError;
        try (var pool = Executors.newVirtualThreadPerTaskExecutor();
             var input = new java.io.PipedInputStream(); var client = new java.io.PipedOutputStream(input);
             var replies = new java.io.PipedInputStream(); var output = new java.io.PipedOutputStream(replies)) {
            var serving = pool.submit(() -> { McpStdio.serve(dupRuntime, input, output); return null; });
            var modernCall = Json.bytes(Json.map("jsonrpc", "2.0", "id", "dup", "method", "tools/call",
                    "params", modern(Json.map("name", "getItem", "arguments", Json.map("path", Json.map("id", "1"))))));
            client.write(modernCall); client.write('\n'); client.flush();
            check(dupStarted.await(3, java.util.concurrent.TimeUnit.SECONDS));
            client.write(modernCall); client.write('\n'); client.flush();
            var read = pool.submit(() -> new java.io.BufferedReader(new java.io.InputStreamReader(replies, StandardCharsets.UTF_8)).readLine());
            dupError = Json.object(Json.parse(read.get(3, java.util.concurrent.TimeUnit.SECONDS)));
            client.write(Json.bytes(Json.map("jsonrpc", "2.0", "method", "notifications/cancelled", "params", Json.map("requestId", "dup"))));
            client.write('\n'); client.flush();
            check(dupCancelled.await(3, java.util.concurrent.TimeUnit.SECONDS));
            client.close();
            serving.get(3, java.util.concurrent.TimeUnit.SECONDS);
        }
        equal(((Number) Json.object(dupError.get("error")).get("code")).intValue(), -32600);
        check(!dupError.containsKey("id"));
    }

    private static byte[] rpc(String method, Map<String, Object> params) { return Json.bytes(Json.map("jsonrpc", "2.0", "id", "test", "method", method, "params", params)); }
    private static Map<String, Object> modern(Map<String, Object> params) { var copy = new java.util.LinkedHashMap<>(params); copy.put("_meta", Json.map("io.modelcontextprotocol/protocolVersion", "2026-07-28", "io.modelcontextprotocol/clientCapabilities", Map.of())); return copy; }
    private static Map<String, String> modernHeaders(String method, String name) { var map = new java.util.LinkedHashMap<String, String>(); map.put("MCP-Protocol-Version", "2026-07-28"); map.put("Mcp-Method", method); if (name != null) map.put("Mcp-Name", name); return map; }
    private static Map<String, Object> result(McpRuntime.Reply reply) { return Json.object(Json.object(Json.parse(reply.body())).get("result")); }
    private static int code(McpRuntime.Reply reply) { return ((Number) Json.object(Json.object(Json.parse(reply.body())).get("error")).get("code")).intValue(); }
    private static void equal(Object actual, Object expected) { checks++; if (!java.util.Objects.equals(actual, expected)) throw new AssertionError("Expected " + expected + " but got " + actual); }
    private static void check(boolean condition) { checks++; if (!condition) throw new AssertionError("Check failed"); }
    private static void rejects(Runnable action) { checks++; try { action.run(); } catch (IllegalArgumentException expected) { return; } throw new AssertionError("Expected rejection"); }
    private interface IoAction { void run() throws IOException, InterruptedException; }
    private static void rejectsIo(IoAction action) throws InterruptedException { checks++; try { action.run(); } catch (IOException expected) { return; } throw new AssertionError("Expected I/O rejection"); }
}
