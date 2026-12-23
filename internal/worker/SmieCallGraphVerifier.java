import java.io.*;
import java.lang.classfile.*;
import java.lang.classfile.instruction.*;
import java.lang.constant.ClassDesc;
import java.lang.constant.DirectMethodHandleDesc;
import java.lang.reflect.AccessFlag;
import java.nio.file.*;
import java.util.*;
import java.util.jar.JarFile;

/**
 * Pure JDK 27 Class-File API verifier for cross-service Vev {@code Db} transaction boundaries
 * and multi-tenant isolation (zero Gradle dependency, reads compiled module JARs or directories).
 *
 * Enforces all 8 Vev call-graph rules:
 * 1. READ->WRITE
 * 2. ISOLATION-ELEVATION
 * 3. NESTED-ISOLATED
 * 4. ESCAPED-SCOPE
 * 5. SCHEDULED-NO-TENANT
 * 6. NESTED-EXPLICIT-TENANT
 * 7. SPRING-TRANSACTIONAL
 * 8. EXTERNAL-IO-IN-TX
 */
public final class SmieCallGraphVerifier {
    private static final String DB = "no/beint/vev/Db";
    private static final Set<String> READ_OPENERS = Set.of(
            "read", "tenantRead", "readNew", "tenantReadNew", "readRepeatable", "tenantReadRepeatable");
    private static final Set<String> WRITE_OPENERS = Set.of(
            "write", "tenantWrite", "writeNew", "tenantWriteNew", "writeSerializable", "tenantWriteSerializable",
            "writeIsolated", "tenantWriteIsolated");
    private static final Set<String> WRITE_JOINERS = Set.of(
            "write", "tenantWrite", "writeSerializable", "tenantWriteSerializable",
            "savepoint", "tenantSavepoint", "beforeCommit", "requireWriteTransaction");
    private static final Set<String> ISOLATION_RAISERS = Set.of(
            "readRepeatable", "tenantReadRepeatable", "writeSerializable", "tenantWriteSerializable");
    private static final Set<String> ISOLATED_CALLS = Set.of("writeIsolated", "tenantWriteIsolated");
    private static final Set<String> NEW_TX_OPENERS = Set.of("readNew", "tenantReadNew", "writeNew", "tenantWriteNew");
    private static final Set<String> AMBIENT_TENANT_DB = Set.of(
            "tenantRead", "tenantWrite", "tenantReadNew", "tenantWriteNew",
            "tenantReadRepeatable", "tenantWriteSerializable", "tenantWriteIsolated",
            "tenantSavepoint", "currentTenantId");
    private static final Set<String> EXPLICIT_TENANT_DB = Set.of(
            "read", "write", "readRepeatable", "writeSerializable", "savepoint");
    private static final Set<String> EXPLICIT_TENANT_LABELS = Set.of(
            "read(int)", "write(int)", "readRepeatable(int)", "writeSerializable(int)", "savepoint(int)");
    private static final Set<String> SCOPE_DESCRIPTORS = Set.of(
            "Lno/beint/vev/ReadScope;", "Lno/beint/vev/WriteScope;",
            "Lno/beint/vev/TenantReadScope;", "Lno/beint/vev/TenantWriteScope;");
    private static final Set<String> DEFERRED_OR_ASYNC_SINKS = Set.of(
            "afterCommit", "afterCompletion", "execute", "submit", "supplyAsync", "runAsync", "runConcurrently");
    private static final Set<String> TRANSACTIONAL_ANNOTATIONS = Set.of(
            "Lorg/springframework/transaction/annotation/Transactional;",
            "Ljakarta/transaction/Transactional;");
    private static final String ASYNC_ANNOTATION = "Lorg/springframework/scheduling/annotation/Async;";
    private static final String EVENT_LISTENER_ANNOTATION = "Lorg/springframework/context/event/EventListener;";
    private static final String TRANSACTIONAL_EVENT_LISTENER_ANNOTATION =
            "Lorg/springframework/transaction/event/TransactionalEventListener;";
    private static final Set<String> APPLICATION_EVENT_PUBLISHERS = Set.of(
            "org/springframework/context/ApplicationEventPublisher",
            "org/springframework/context/ApplicationContext",
            "org/springframework/context/ConfigurableApplicationContext",
            "org/springframework/web/context/WebApplicationContext");
    private static final Set<String> SYNC_JAVA_UTIL_LAMBDA_METHODS = Set.of(
            "forEach", "removeIf", "compute", "computeIfAbsent", "computeIfPresent", "merge",
            "ifPresent", "ifPresentOrElse");
    private static final String SPRING_HTTP_EXCHANGE_PREFIX = "Lorg/springframework/web/service/annotation/";
    private static final Map<String, Set<String>> BUILTIN_EXTERNAL_IO_SINKS = Map.ofEntries(
            Map.entry("org/springframework/web/client/RestClient$ResponseSpec", Set.of("body", "toEntity", "toBodilessEntity")),
            Map.entry("org/springframework/web/client/RestClient$RequestHeadersSpec", Set.of("exchange")),
            Map.entry("org/springframework/web/client/RestClient$RequestBodySpec", Set.of("exchange")),
            Map.entry("org/springframework/web/client/RestClient$RequestHeadersUriSpec", Set.of("exchange")),
            Map.entry("org/springframework/web/client/RestClient$RequestBodyUriSpec", Set.of("exchange")),
            Map.entry("org/springframework/web/client/RestTemplate", Set.of(
                    "exchange", "execute", "getForObject", "getForEntity", "postForObject", "postForEntity",
                    "postForLocation", "put", "delete", "patchForObject", "headForHeaders", "optionsForAllow")),
            Map.entry("org/springframework/web/reactive/function/client/WebClient$RequestHeadersSpec",
                    Set.of("retrieve", "exchange", "exchangeToMono", "exchangeToFlux")),
            Map.entry("java/net/http/HttpClient", Set.of("send", "sendAsync")),
            Map.entry("java/net/URL", Set.of("openConnection", "openStream")),
            Map.entry("java/net/HttpURLConnection", Set.of("connect", "getResponseCode", "getInputStream", "getOutputStream")),
            Map.entry("javax/net/ssl/HttpsURLConnection", Set.of("connect", "getResponseCode", "getInputStream", "getOutputStream")),
            Map.entry("okhttp3/Call", Set.of("execute", "enqueue")),
            Map.entry("org/apache/hc/client5/http/classic/HttpClient", Set.of("execute")),
            Map.entry("org/apache/http/client/HttpClient", Set.of("execute")),
            Map.entry("jakarta/mail/Transport", Set.of("send", "sendMessage")),
            Map.entry("com/apollographql/apollo/ApolloCall", Set.of("execute", "executeV3")),
            Map.entry("java/net/Socket", Set.of("connect")),
            Map.entry("javax/net/ssl/SSLSocket", Set.of("startHandshake")),
            Map.entry("javax/net/ssl/SSLSocketFactory", Set.of("createSocket")),
            Map.entry("org/xbill/DNS/Lookup", Set.of("run"))
    );

    private record MethodKey(String owner, String name, String desc) {
        String shortName() { return owner.replace('/', '.') + "." + name; }
    }

    private record PendingLambda(MethodKey target, String indyDesc) {}
    private record PublishedEvent(MethodKey caller, String eventType) {}
    private record RunBlockingCall(MethodKey caller, String suspendLambdaOwner) {}

    public static String verify(
            List<String> inputPaths,
            List<String> rawPrefixes,
            List<String> rawTenantBinders,
            boolean forbidTransactional,
            boolean forbidExternalIo
    ) throws IOException {
        List<String> prefixes = rawPrefixes.stream()
                .map(SmieCallGraphVerifier::normalizePrefix)
                .filter(p -> !p.isEmpty())
                .toList();
        Set<String> tenantBinders = new HashSet<>();
        for (String binder : rawTenantBinders) {
            if (!binder.isBlank()) tenantBinders.add(normalizeMember(binder));
        }
        Set<String> entryPointAnnotations = Set.of("Lorg/springframework/scheduling/annotation/Scheduled;");

        Map<MethodKey, Set<MethodKey>> normalEdges = new HashMap<>();
        Map<MethodKey, Set<MethodKey>> ioOnlyEdges = new HashMap<>();
        Map<MethodKey, Set<MethodKey>> noTenantBindOverrides = new HashMap<>();
        Set<MethodKey> earlyReturnReadOnlyMethods = new HashSet<>();
        Map<MethodKey, Set<String>> directDbCalls = new HashMap<>();
        Map<MethodKey, Set<String>> directReadTraversalDbCalls = new HashMap<>();
        Map<MethodKey, Set<String>> directAmbientTenant = new HashMap<>();
        Map<MethodKey, Set<String>> directExplicitTenant = new HashMap<>();
        Map<MethodKey, Set<String>> directExternalIo = new HashMap<>();
        Map<MethodKey, List<String>> readLambdas = new LinkedHashMap<>();
        Map<MethodKey, List<String>> writeLambdas = new LinkedHashMap<>();
        Map<MethodKey, List<String>> ioTxLambdas = new LinkedHashMap<>();
        Map<MethodKey, List<String>> tenantLambdas = new LinkedHashMap<>();
        Set<MethodKey> entryPointMethods = new LinkedHashSet<>();
        Set<MethodKey> asyncMethods = new HashSet<>();
        Set<MethodKey> transactionalEventListeners = new HashSet<>();
        Map<String, Set<MethodKey>> eventListeners = new HashMap<>();
        List<PublishedEvent> publishedEvents = new ArrayList<>();
        List<RunBlockingCall> runBlockingCalls = new ArrayList<>();
        Map<String, Set<String>> subtypes = new HashMap<>();
        Map<String, Set<String>> supertypes = new HashMap<>();
        Set<MethodKey> allMethods = new HashSet<>();
        Set<String> escapedScopes = new TreeSet<>();
        Set<String> transactionalUses = new TreeSet<>();

        ClassFile classFile = ClassFile.of();
        List<byte[]> classBytesList = loadAllClassBytes(inputPaths);

        for (byte[] classBytes : classBytesList) {
            ClassModel model = classFile.parse(classBytes);
            String owner = model.thisClass().asInternalName();
            if (!matchesPrefix(owner, prefixes)) continue;

            boolean[] classFlags = new boolean[1];
            model.findAttribute(Attributes.runtimeVisibleAnnotations()).ifPresent(anns -> {
                for (var ann : anns.annotations()) {
                    String cname = ann.className().stringValue();
                    if (forbidTransactional && TRANSACTIONAL_ANNOTATIONS.contains(cname)) {
                        transactionalUses.add(owner.replace('/', '.'));
                    }
                    if (ASYNC_ANNOTATION.equals(cname)) {
                        classFlags[0] = true;
                    }
                }
            });

            model.superclass().ifPresent(sc -> {
                String sup = sc.asInternalName();
                if (!sup.equals("java/lang/Object")) {
                    supertypes.computeIfAbsent(owner, k -> new HashSet<>()).add(sup);
                }
                if (matchesPrefix(sup, prefixes)) subtypes.computeIfAbsent(sup, k -> new HashSet<>()).add(owner);
            });
            for (var iface : model.interfaces()) {
                String iname = iface.asInternalName();
                supertypes.computeIfAbsent(owner, k -> new HashSet<>()).add(iname);
                if (matchesPrefix(iname, prefixes)) subtypes.computeIfAbsent(iname, k -> new HashSet<>()).add(owner);
            }

            for (var method : model.methods()) {
                String methodName = method.methodName().stringValue();
                MethodKey mk = new MethodKey(owner, methodName, method.methodType().stringValue());
                allMethods.add(mk);
                if (classFlags[0]) asyncMethods.add(mk);

                method.findAttribute(Attributes.runtimeVisibleAnnotations()).ifPresent(anns -> {
                    for (var ann : anns.annotations()) {
                        String cname = ann.className().stringValue();
                        if (entryPointAnnotations.contains(cname)) {
                            entryPointMethods.add(mk);
                        } else if (forbidTransactional && TRANSACTIONAL_ANNOTATIONS.contains(cname)) {
                            transactionalUses.add(mk.shortName());
                        } else if (ASYNC_ANNOTATION.equals(cname)) {
                            asyncMethods.add(mk);
                        } else if (TRANSACTIONAL_EVENT_LISTENER_ANNOTATION.equals(cname)) {
                            transactionalEventListeners.add(mk);
                        } else if (EVENT_LISTENER_ANNOTATION.equals(cname)) {
                            for (String eventType : extractEventListenerTypes(method.methodTypeSymbol(), ann.elements())) {
                                eventListeners.computeIfAbsent(eventType, k -> new HashSet<>()).add(mk);
                            }
                        } else if (forbidExternalIo && cname.startsWith(SPRING_HTTP_EXCHANGE_PREFIX) && cname.endsWith("Exchange;")) {
                            directExternalIo.computeIfAbsent(mk, k -> new HashSet<>()).add("@HttpExchange(" + mk.shortName() + ")");
                        }
                    }
                });

                var codeOpt = method.code();
                if (codeOpt.isEmpty()) continue;
                List<CodeElement> elements = codeOpt.get().elementList();
                boolean earlyReturnIfReadOnly = hasEarlyReturnWhenNotInWriteTransaction(elements);
                if (earlyReturnIfReadOnly) earlyReturnReadOnlyMethods.add(mk);

                Set<MethodKey> methodNormalEdges = null;
                Set<MethodKey> methodNoTenantEdges = null;
                boolean hasNoTenantOverride = false;
                Map<Integer, String> localTypes = initialLocalTypes(owner, method.flags().has(AccessFlag.STATIC), method.methodTypeSymbol());
                String lastRefType = null;
                List<PendingLambda> pendingLambdas = new ArrayList<>();
                String pendingSuspendLambdaOwner = null;

                for (int idx = 0; idx < elements.size(); idx++) {
                    var el = elements.get(idx);
                    if (el instanceof LocalVariable lv) {
                        String lvType = descriptorToInternalName(lv.type().stringValue());
                        if (lvType != null) localTypes.putIfAbsent(lv.slot(), lvType);
                        continue;
                    }
                    if (el instanceof LabelTarget) {
                        lastRefType = null;
                        continue;
                    }
                    if (el instanceof NewObjectInstruction newObj) {
                        lastRefType = newObj.className().asInternalName();
                        continue;
                    }
                    if (el instanceof TypeCheckInstruction tc) {
                        lastRefType = tc.opcode() == Opcode.CHECKCAST ? tc.type().asInternalName() : null;
                        continue;
                    }
                    if (el instanceof FieldInstruction fi) {
                        Opcode op = fi.opcode();
                        if (op == Opcode.GETFIELD || op == Opcode.GETSTATIC) {
                            lastRefType = descriptorToInternalName(fi.type().stringValue());
                        }
                        continue;
                    }
                    if (el instanceof LoadInstruction li) {
                        if (li.opcode() == Opcode.ALOAD || li.opcode() == Opcode.ALOAD_0 || li.opcode() == Opcode.ALOAD_1
                                || li.opcode() == Opcode.ALOAD_2 || li.opcode() == Opcode.ALOAD_3 || li.opcode() == Opcode.ALOAD_W) {
                            lastRefType = localTypes.get(li.slot());
                        }
                        continue;
                    }
                    if (el instanceof StoreInstruction si) {
                        if (si.opcode() == Opcode.ASTORE || si.opcode() == Opcode.ASTORE_0 || si.opcode() == Opcode.ASTORE_1
                                || si.opcode() == Opcode.ASTORE_2 || si.opcode() == Opcode.ASTORE_3 || si.opcode() == Opcode.ASTORE_W) {
                            if (lastRefType != null) localTypes.put(si.slot(), lastRefType);
                            else localTypes.remove(si.slot());
                        }
                        continue;
                    }
                    if (el instanceof ConstantInstruction ci) {
                        if (ci.opcode() == Opcode.ACONST_NULL || !isNextKotlinNullCheck(elements, idx)) {
                            lastRefType = null;
                        }
                        continue;
                    }
                    if (el instanceof InvokeDynamicInstruction indy) {
                        String indyDesc = indy.typeSymbol().descriptorString();
                        for (var arg : indy.bootstrapArgs()) {
                            if (arg instanceof DirectMethodHandleDesc dmh) {
                                String own = dmh.owner().descriptorString();
                                if (own.startsWith("L") && own.endsWith(";")) own = own.substring(1, own.length() - 1);
                                pendingLambdas.add(new PendingLambda(new MethodKey(own, dmh.methodName(), dmh.lookupDescriptor()), indyDesc));
                            }
                        }
                        lastRefType = returnInternalName(indyDesc);
                    } else if (el instanceof InvokeInstruction inv) {
                        String targetOwner = inv.owner().asInternalName();
                        String targetName = inv.name().stringValue();
                        String targetDesc = inv.type().stringValue();

                        if (APPLICATION_EVENT_PUBLISHERS.contains(targetOwner) && targetName.equals("publishEvent")) {
                            if (lastRefType != null && !lastRefType.equals("java/lang/Object")) {
                                publishedEvents.add(new PublishedEvent(mk, lastRefType));
                            }
                        }
                        if (targetOwner.equals("kotlin/jvm/internal/Intrinsics")
                                && targetName.startsWith("checkNotNull")
                                && targetDesc.endsWith(")V")) {
                            // preserves stack top
                        } else if (targetName.equals("<init>")) {
                            lastRefType = targetOwner;
                        } else {
                            lastRefType = returnInternalName(targetDesc);
                        }

                        if (forbidExternalIo && BUILTIN_EXTERNAL_IO_SINKS.getOrDefault(targetOwner, Set.of()).contains(targetName)) {
                            String simpleOwner = targetOwner.substring(targetOwner.lastIndexOf('/') + 1);
                            directExternalIo.computeIfAbsent(mk, k -> new HashSet<>()).add(simpleOwner + "." + targetName);
                        }

                        if (!pendingLambdas.isEmpty() && DEFERRED_OR_ASYNC_SINKS.contains(targetName)) {
                            for (PendingLambda pl : pendingLambdas) {
                                for (String scopeDesc : SCOPE_DESCRIPTORS) {
                                    if (pl.indyDesc.contains(scopeDesc)) {
                                        escapedScopes.add(mk.shortName() + " passes captured Vev Scope to "
                                                + targetOwner.replace('/', '.') + "." + targetName);
                                        break;
                                    }
                                }
                            }
                        }

                        if (targetOwner.equals(DB)) {
                            boolean isExplicitTenant = EXPLICIT_TENANT_DB.contains(targetName) && targetDesc.startsWith("(I");
                            boolean isAmbientTenant = AMBIENT_TENANT_DB.contains(targetName);
                            if (isAmbientTenant) {
                                directAmbientTenant.computeIfAbsent(mk, k -> new HashSet<>()).add(targetName);
                            }
                            if (isExplicitTenant && !NEW_TX_OPENERS.contains(targetName)) {
                                directExplicitTenant.computeIfAbsent(mk, k -> new HashSet<>()).add(targetName + "(int)");
                            }
                            if (NEW_TX_OPENERS.contains(targetName)) {
                                for (PendingLambda pl : pendingLambdas) {
                                    ioTxLambdas.computeIfAbsent(pl.target, k -> new ArrayList<>()).add(mk.shortName() + " [" + targetName + "]");
                                    ioOnlyEdges.computeIfAbsent(mk, k -> new HashSet<>()).add(pl.target);
                                }
                                pendingLambdas.clear();
                            } else {
                                directDbCalls.computeIfAbsent(mk, k -> new HashSet<>()).add(targetName);
                                if (!earlyReturnIfReadOnly) {
                                    directReadTraversalDbCalls.computeIfAbsent(mk, k -> new HashSet<>()).add(targetName);
                                }
                                if (!pendingLambdas.isEmpty()) {
                                    for (PendingLambda pl : pendingLambdas) {
                                        if (READ_OPENERS.contains(targetName)) {
                                            readLambdas.computeIfAbsent(pl.target, k -> new ArrayList<>()).add(mk.shortName() + " [" + targetName + "]");
                                            ioTxLambdas.computeIfAbsent(pl.target, k -> new ArrayList<>()).add(mk.shortName() + " [" + targetName + "]");
                                        } else if (WRITE_OPENERS.contains(targetName)) {
                                            writeLambdas.computeIfAbsent(pl.target, k -> new ArrayList<>()).add(mk.shortName() + " [" + targetName + "]");
                                            ioTxLambdas.computeIfAbsent(pl.target, k -> new ArrayList<>()).add(mk.shortName() + " [" + targetName + "]");
                                        }
                                        if (isExplicitTenant || isAmbientTenant) {
                                            tenantLambdas.computeIfAbsent(pl.target, k -> new ArrayList<>()).add(mk.shortName() + " [" + targetName + "]");
                                        }
                                        if (!targetName.equals("afterCommit") && !targetName.equals("afterCompletion")) {
                                            if (isExplicitTenant && !hasNoTenantOverride) {
                                                hasNoTenantOverride = true;
                                                methodNoTenantEdges = methodNormalEdges != null ? new HashSet<>(methodNormalEdges) : new HashSet<>();
                                            }
                                            if (methodNormalEdges == null) methodNormalEdges = new HashSet<>();
                                            methodNormalEdges.add(pl.target);
                                            if (hasNoTenantOverride && !isExplicitTenant) {
                                                methodNoTenantEdges.add(pl.target);
                                            }
                                        }
                                    }
                                    pendingLambdas.clear();
                                }
                            }
                        } else if (matchesPrefix(targetOwner, prefixes)) {
                            boolean bindsTenant = tenantBinders.contains(targetOwner + "." + targetName);
                            MethodKey targetMk = new MethodKey(targetOwner, targetName, targetDesc);
                            if (bindsTenant && !hasNoTenantOverride) {
                                hasNoTenantOverride = true;
                                methodNoTenantEdges = methodNormalEdges != null ? new HashSet<>(methodNormalEdges) : new HashSet<>();
                            }
                            if (methodNormalEdges == null) methodNormalEdges = new HashSet<>();
                            methodNormalEdges.add(targetMk);
                            if (hasNoTenantOverride && !bindsTenant) {
                                methodNoTenantEdges.add(targetMk);
                            }
                            if (targetName.equals("<init>")) {
                                pendingSuspendLambdaOwner = targetOwner;
                            }
                            if (!pendingLambdas.isEmpty() && !targetName.equals("execute") && !targetName.equals("submit")
                                    && !targetName.equals("afterCommit") && !targetName.equals("afterCompletion")) {
                                for (PendingLambda pl : pendingLambdas) {
                                    methodNormalEdges.add(pl.target);
                                    if (hasNoTenantOverride && !bindsTenant) {
                                        methodNoTenantEdges.add(pl.target);
                                    }
                                }
                                pendingLambdas.clear();
                            }
                        } else if (isSynchronousLambdaInvoker(targetOwner, targetName)) {
                            if (!pendingLambdas.isEmpty()) {
                                if (methodNormalEdges == null) methodNormalEdges = new HashSet<>();
                                for (PendingLambda pl : pendingLambdas) {
                                    methodNormalEdges.add(pl.target);
                                    if (hasNoTenantOverride) {
                                        methodNoTenantEdges.add(pl.target);
                                    }
                                }
                                pendingLambdas.clear();
                            }
                            if (targetOwner.equals("kotlinx/coroutines/BuildersKt") && pendingSuspendLambdaOwner != null) {
                                runBlockingCalls.add(new RunBlockingCall(mk, pendingSuspendLambdaOwner));
                                pendingSuspendLambdaOwner = null;
                            }
                        } else if (targetOwner.startsWith("kotlinx/coroutines/")) {
                            pendingSuspendLambdaOwner = null;
                            pendingLambdas.clear();
                        } else if (targetOwner.startsWith("java/util/concurrent/") && DEFERRED_OR_ASYNC_SINKS.contains(targetName)) {
                            pendingLambdas.clear();
                        }
                    }
                }
                if (methodNormalEdges != null) normalEdges.put(mk, methodNormalEdges);
                if (hasNoTenantOverride) noTenantBindOverrides.put(mk, methodNoTenantEdges);
            }
        }

        for (RunBlockingCall call : runBlockingCalls) {
            MethodKey invokeSuspend = new MethodKey(call.suspendLambdaOwner, "invokeSuspend", "(Ljava/lang/Object;)Ljava/lang/Object;");
            if (allMethods.contains(invokeSuspend)) {
                normalEdges.computeIfAbsent(call.caller, k -> new HashSet<>()).add(invokeSuspend);
                Set<MethodKey> override = noTenantBindOverrides.get(call.caller);
                if (override != null) override.add(invokeSuspend);
            }
        }

        for (PublishedEvent published : publishedEvents) {
            for (MethodKey listener : matchingEventListeners(
                    published.eventType, eventListeners, supertypes, subtypes, prefixes, asyncMethods, transactionalEventListeners)) {
                normalEdges.computeIfAbsent(published.caller, k -> new HashSet<>()).add(listener);
                Set<MethodKey> override = noTenantBindOverrides.get(published.caller);
                if (override != null) override.add(listener);
            }
        }

        Map<String, Set<String>> transitiveSubtypesCache = new HashMap<>();
        Map<MethodKey, List<MethodKey>> overridesCache = new HashMap<>();

        List<MethodKey> writeJoinerSinks = readLambdas.isEmpty() ? List.of() : matchingCallers(directReadTraversalDbCalls, WRITE_JOINERS);
        List<MethodKey> isolationRaiserSinks = (readLambdas.isEmpty() && writeLambdas.isEmpty()) ? List.of() : matchingCallers(directDbCalls, ISOLATION_RAISERS);
        List<MethodKey> isolatedSinks = (readLambdas.isEmpty() && writeLambdas.isEmpty()) ? List.of() : matchingCallers(directDbCalls, ISOLATED_CALLS);
        List<MethodKey> explicitTenantSinks = tenantLambdas.isEmpty() ? List.of() : matchingCallers(directExplicitTenant, EXPLICIT_TENANT_LABELS);
        List<MethodKey> ambientTenantSinks = entryPointMethods.isEmpty() ? List.of() : matchingCallers(directAmbientTenant, AMBIENT_TENANT_DB);
        boolean checkIo = !ioTxLambdas.isEmpty() && !directExternalIo.isEmpty();
        boolean anyGraphCheck = !writeJoinerSinks.isEmpty() || !isolationRaiserSinks.isEmpty()
                || !isolatedSinks.isEmpty() || !explicitTenantSinks.isEmpty()
                || !ambientTenantSinks.isEmpty() || checkIo;

        Map<MethodKey, Set<MethodKey>> expandedEdges = anyGraphCheck
                ? expand(normalEdges, subtypes, allMethods, asyncMethods, transitiveSubtypesCache, overridesCache) : Map.of();
        Map<MethodKey, Set<MethodKey>> expandedIoOnlyEdges = (checkIo && !ioOnlyEdges.isEmpty())
                ? expand(ioOnlyEdges, subtypes, allMethods, asyncMethods, transitiveSubtypesCache, overridesCache) : Map.of();
        Map<MethodKey, Set<MethodKey>> expandedNoTenantOverrides = (!ambientTenantSinks.isEmpty() && !noTenantBindOverrides.isEmpty())
                ? expand(noTenantBindOverrides, subtypes, allMethods, asyncMethods, transitiveSubtypesCache, overridesCache) : Map.of();
        Map<MethodKey, List<MethodKey>> revExpandedEdges = anyGraphCheck ? reverseEdges(expandedEdges) : Map.of();

        List<String> violations = new ArrayList<>();

        if (!writeJoinerSinks.isEmpty()) {
            Set<MethodKey> canReach = reverseReachable(writeJoinerSinks, revExpandedEdges, Map.of(),
                    (caller, target) -> !earlyReturnReadOnlyMethods.contains(caller));
            Map<String, String> readToWrite = new TreeMap<>();
            for (var entry : readLambdas.entrySet()) {
                if (!canReach.contains(entry.getKey())) continue;
                for (var hit : allReachableDbCalls(entry.getKey(), expandedEdges, null, canReach, directReadTraversalDbCalls, WRITE_JOINERS).entrySet()) {
                    readToWrite.putIfAbsent(hit.getKey(), entry.getValue().getFirst() + " :: " + hit.getValue());
                }
            }
            readToWrite.forEach((target, trace) -> violations.add("READ->WRITE: " + target + "\n    " + trace));
        }

        if (!isolationRaiserSinks.isEmpty()) {
            Set<MethodKey> canReach = reverseReachable(isolationRaiserSinks, revExpandedEdges, Map.of(), null);
            Map<MethodKey, List<String>> rcLambdas = new LinkedHashMap<>();
            readLambdas.forEach((k, v) -> { if (canReach.contains(k) && v.stream().anyMatch(s -> !s.contains("Repeatable"))) rcLambdas.put(k, v); });
            writeLambdas.forEach((k, v) -> { if (canReach.contains(k) && v.stream().anyMatch(s -> !s.contains("Serializable"))) rcLambdas.putIfAbsent(k, v); });
            Map<String, String> isoElevations = new TreeMap<>();
            for (var entry : rcLambdas.entrySet()) {
                for (var hit : allReachableDbCalls(entry.getKey(), expandedEdges, null, canReach, directDbCalls, ISOLATION_RAISERS).entrySet()) {
                    isoElevations.putIfAbsent(hit.getKey(), entry.getValue().getFirst() + " :: " + hit.getValue());
                }
            }
            isoElevations.forEach((target, trace) -> violations.add("ISOLATION-ELEVATION: " + target + "\n    " + trace));
        }

        if (!isolatedSinks.isEmpty()) {
            Set<MethodKey> canReach = reverseReachable(isolatedSinks, revExpandedEdges, Map.of(), null);
            Map<MethodKey, List<String>> allTxLambdas = new LinkedHashMap<>();
            readLambdas.forEach((k, v) -> { if (canReach.contains(k)) allTxLambdas.put(k, v); });
            writeLambdas.forEach((k, v) -> { if (canReach.contains(k)) allTxLambdas.put(k, v); });
            Map<String, String> nestedIsolated = new TreeMap<>();
            for (var entry : allTxLambdas.entrySet()) {
                for (var hit : allReachableDbCalls(entry.getKey(), expandedEdges, null, canReach, directDbCalls, ISOLATED_CALLS).entrySet()) {
                    nestedIsolated.putIfAbsent(hit.getKey(), entry.getValue().getFirst() + " :: " + hit.getValue());
                }
            }
            nestedIsolated.forEach((target, trace) -> violations.add("NESTED-ISOLATED: " + target + "\n    " + trace));
        }

        escapedScopes.forEach(s -> violations.add("ESCAPED-SCOPE: " + s));

        if (!ambientTenantSinks.isEmpty()) {
            Set<MethodKey> canReach = reverseReachable(ambientTenantSinks, revExpandedEdges, Map.of(),
                    expandedNoTenantOverrides.isEmpty() ? null : (caller, target) -> {
                        Set<MethodKey> allowed = expandedNoTenantOverrides.get(caller);
                        return allowed == null || allowed.contains(target);
                    });
            Map<String, String> scheduledNoTenant = new TreeMap<>();
            for (MethodKey entry : entryPointMethods) {
                if (!canReach.contains(entry)) continue;
                for (var hit : allReachableDbCalls(entry, expandedEdges, expandedNoTenantOverrides, canReach, directAmbientTenant, AMBIENT_TENANT_DB).entrySet()) {
                    scheduledNoTenant.putIfAbsent(entry.shortName() + " -> " + hit.getKey(), hit.getValue());
                }
            }
            scheduledNoTenant.forEach((target, trace) -> violations.add("SCHEDULED-NO-TENANT: " + target + "\n    " + trace));
        }

        if (!explicitTenantSinks.isEmpty()) {
            Set<MethodKey> canReach = reverseReachable(explicitTenantSinks, revExpandedEdges, Map.of(), null);
            Map<String, String> nestedExplicitTenant = new TreeMap<>();
            for (var entry : tenantLambdas.entrySet()) {
                if (!canReach.contains(entry.getKey())) continue;
                for (var hit : allReachableDbCalls(entry.getKey(), expandedEdges, null, canReach, directExplicitTenant, EXPLICIT_TENANT_LABELS).entrySet()) {
                    nestedExplicitTenant.putIfAbsent(hit.getKey(), entry.getValue().getFirst() + " :: " + hit.getValue());
                }
            }
            nestedExplicitTenant.forEach((target, trace) -> violations.add("NESTED-EXPLICIT-TENANT: " + target + "\n    " + trace));
        }

        transactionalUses.forEach(s -> violations.add("SPRING-TRANSACTIONAL: " + s + " is annotated with @Transactional; use Vev Db instead"));

        if (checkIo) {
            Map<MethodKey, List<MethodKey>> revIoOnly = expandedIoOnlyEdges.isEmpty() ? Map.of() : reverseEdges(expandedIoOnlyEdges);
            Set<MethodKey> canReach = reverseReachable(directExternalIo.keySet(), revExpandedEdges, revIoOnly, null);
            Map<String, String> externalIoInTx = new TreeMap<>();
            for (var entry : ioTxLambdas.entrySet()) {
                if (!canReach.contains(entry.getKey())) continue;
                for (var hit : allReachableSinks(entry.getKey(), expandedEdges, expandedIoOnlyEdges, canReach, directExternalIo).entrySet()) {
                    externalIoInTx.putIfAbsent(entry.getValue().getFirst() + " -> " + hit.getKey(), hit.getValue());
                }
            }
            externalIoInTx.forEach((target, trace) -> violations.add("EXTERNAL-IO-IN-TX: " + target + "\n    " + trace));
        }

        if (violations.isEmpty()) return null;
        StringBuilder sb = new StringBuilder("Vev call-graph transaction violations (" + violations.size() + "):\n");
        for (String v : violations) sb.append("  ").append(v).append('\n');
        return sb.toString();
    }

    private static List<byte[]> loadAllClassBytes(List<String> inputPaths) throws IOException {
        List<File> files = inputPaths.stream().map(File::new).filter(File::exists)
                .sorted(Comparator.comparing(File::getAbsolutePath)).toList();
        try {
            return files.parallelStream().flatMap(f -> {
                List<byte[]> list = new ArrayList<>();
                try {
                    if (f.isFile() && f.getName().endsWith(".jar")) {
                        try (var jar = new JarFile(f)) {
                            var entries = jar.stream()
                                    .filter(e -> !e.isDirectory() && e.getName().endsWith(".class"))
                                    .sorted(Comparator.comparing(java.util.zip.ZipEntry::getName))
                                    .toList();
                            for (var e : entries) {
                                try (var in = jar.getInputStream(e)) {
                                    list.add(in.readAllBytes());
                                }
                            }
                        }
                    } else if (f.isDirectory()) {
                        try (var walk = Files.walk(f.toPath())) {
                            for (Path p : walk.filter(x -> x.toString().endsWith(".class")).sorted().toList()) {
                                list.add(Files.readAllBytes(p));
                            }
                        }
                    }
                } catch (IOException ex) {
                    throw new UncheckedIOException(ex);
                }
                return list.stream();
            }).toList();
        } catch (UncheckedIOException ex) {
            throw ex.getCause();
        }
    }

    private static boolean hasEarlyReturnWhenNotInWriteTransaction(List<CodeElement> elements) {
        for (int i = 0; i < elements.size(); i++) {
            if (elements.get(i) instanceof InvokeInstruction inv) {
                if (inv.owner().asInternalName().equals(DB) && inv.name().stringValue().equals("inWriteTransaction")) {
                    for (int j = i + 1; j < Math.min(elements.size(), i + 6); j++) {
                        if (elements.get(j) instanceof BranchInstruction branch && branch.opcode() == Opcode.IFNE) {
                            for (int k = j + 1; k < Math.min(elements.size(), j + 5); k++) {
                                if (elements.get(k) instanceof ReturnInstruction) return true;
                                if (elements.get(k) instanceof InvokeInstruction) return false;
                            }
                            return false;
                        }
                    }
                }
                return false;
            }
        }
        return false;
    }

    private static boolean isSynchronousLambdaInvoker(String targetOwner, String targetName) {
        if (targetOwner.equals("java/lang/ScopedValue$Carrier") || targetOwner.startsWith("kotlin/")) return true;
        if (targetOwner.equals("kotlinx/coroutines/BuildersKt")
                && (targetName.equals("runBlocking") || targetName.equals("runBlocking$default"))) return true;
        if (targetOwner.equals("java/lang/Iterable") && targetName.equals("forEach")) return true;
        return targetOwner.startsWith("java/util/")
                && !targetOwner.startsWith("java/util/concurrent/")
                && SYNC_JAVA_UTIL_LAMBDA_METHODS.contains(targetName);
    }

    private static Map<Integer, String> initialLocalTypes(String owner, boolean isStatic, java.lang.constant.MethodTypeDesc type) {
        Map<Integer, String> locals = new HashMap<>();
        int slot = 0;
        if (!isStatic) { locals.put(0, owner); slot = 1; }
        for (ClassDesc param : type.parameterList()) {
            String desc = param.descriptorString();
            String internal = descriptorToInternalName(desc);
            if (internal != null) locals.put(slot, internal);
            slot += (desc.equals("J") || desc.equals("D")) ? 2 : 1;
        }
        return locals;
    }

    private static String descriptorToInternalName(String desc) {
        return (desc != null && desc.startsWith("L") && desc.endsWith(";")) ? desc.substring(1, desc.length() - 1) : null;
    }

    private static String returnInternalName(String methodDesc) {
        int close = methodDesc.lastIndexOf(')');
        return (close < 0 || close + 1 >= methodDesc.length()) ? null : descriptorToInternalName(methodDesc.substring(close + 1));
    }

    private static boolean isNextKotlinNullCheck(List<CodeElement> elements, int idx) {
        for (int j = idx + 1; j < Math.min(elements.size(), idx + 3); j++) {
            if (elements.get(j) instanceof InvokeInstruction inv) {
                return inv.owner().asInternalName().equals("kotlin/jvm/internal/Intrinsics")
                        && inv.name().stringValue().startsWith("checkNotNull");
            }
        }
        return false;
    }

    private static Set<String> extractEventListenerTypes(java.lang.constant.MethodTypeDesc methodType, List<AnnotationElement> elements) {
        Set<String> types = new HashSet<>();
        for (AnnotationElement elem : elements) {
            String name = elem.name().stringValue();
            if ((name.equals("value") || name.equals("classes")) && elem.value() instanceof AnnotationValue.OfArray arr) {
                for (AnnotationValue v : arr.values()) {
                    if (v instanceof AnnotationValue.OfClass cls) {
                        String internal = descriptorToInternalName(cls.className().stringValue());
                        if (internal != null && !internal.equals("java/lang/Object")) types.add(internal);
                    }
                }
            }
        }
        if (types.isEmpty() && methodType.parameterCount() == 1) {
            String param = descriptorToInternalName(methodType.parameterType(0).descriptorString());
            if (param != null && !param.equals("java/lang/Object")) types.add(param);
        }
        return types;
    }

    private static Set<MethodKey> matchingEventListeners(
            String eventType, Map<String, Set<MethodKey>> eventListeners,
            Map<String, Set<String>> supertypes, Map<String, Set<String>> subtypes,
            List<String> prefixes, Set<MethodKey> asyncMethods, Set<MethodKey> transactionalEventListeners) {
        Set<String> matchedTypes = new HashSet<>();
        Deque<String> up = new ArrayDeque<>();
        up.add(eventType);
        while (!up.isEmpty()) {
            String cur = up.poll();
            if (!matchedTypes.add(cur)) continue;
            for (String sup : supertypes.getOrDefault(cur, Set.of())) {
                if (!sup.equals("java/lang/Object")) up.add(sup);
            }
        }
        if (matchesPrefix(eventType, prefixes)) {
            Deque<String> down = new ArrayDeque<>(subtypes.getOrDefault(eventType, Set.of()));
            while (!down.isEmpty()) {
                String sub = down.poll();
                if (!matchedTypes.add(sub)) continue;
                down.addAll(subtypes.getOrDefault(sub, Set.of()));
            }
        }
        Set<MethodKey> listeners = new HashSet<>();
        for (String type : matchedTypes) {
            for (MethodKey listener : eventListeners.getOrDefault(type, Set.of())) {
                if (!asyncMethods.contains(listener) && !transactionalEventListeners.contains(listener)) {
                    listeners.add(listener);
                }
            }
        }
        return listeners;
    }

    private static String normalizePrefix(String prefix) {
        String normalized = prefix.trim().replace('.', '/');
        return normalized.isEmpty() ? "" : (normalized.endsWith("/") ? normalized : normalized + "/");
    }

    private static String normalizeMember(String member) {
        String trimmed = member.trim();
        int lastDot = trimmed.lastIndexOf('.');
        return lastDot < 0 ? trimmed : trimmed.substring(0, lastDot).replace('.', '/') + "." + trimmed.substring(lastDot + 1);
    }

    private static boolean matchesPrefix(String internalName, List<String> prefixes) {
        if (prefixes.isEmpty()) return true;
        for (String prefix : prefixes) if (internalName.startsWith(prefix)) return true;
        return false;
    }

    private static List<MethodKey> matchingCallers(Map<MethodKey, Set<String>> directCalls, Set<String> targets) {
        List<MethodKey> sinks = new ArrayList<>();
        for (var e : directCalls.entrySet()) {
            if (!Collections.disjoint(e.getValue(), targets)) sinks.add(e.getKey());
        }
        return sinks;
    }

    private static Map<MethodKey, List<MethodKey>> reverseEdges(Map<MethodKey, Set<MethodKey>> edges) {
        Map<MethodKey, List<MethodKey>> rev = HashMap.newHashMap(edges.size());
        for (var e : edges.entrySet()) {
            for (MethodKey to : e.getValue()) rev.computeIfAbsent(to, k -> new ArrayList<>(2)).add(e.getKey());
        }
        return rev;
    }

    private static Set<MethodKey> reverseReachable(
            Collection<MethodKey> sinks,
            Map<MethodKey, List<MethodKey>> revEdges,
            Map<MethodKey, List<MethodKey>> extraRevEdges,
            java.util.function.BiPredicate<MethodKey, MethodKey> edgeFilter) {
        Set<MethodKey> reachable = HashSet.newHashSet(sinks.size() * 2);
        Deque<MethodKey> q = new ArrayDeque<>(sinks.size());
        for (MethodKey sink : sinks) if (reachable.add(sink)) q.add(sink);
        while (!q.isEmpty()) {
            MethodKey cur = q.poll();
            List<MethodKey> callers = revEdges.get(cur);
            if (callers != null) {
                for (MethodKey caller : callers) {
                    if ((edgeFilter == null || edgeFilter.test(caller, cur)) && reachable.add(caller)) q.add(caller);
                }
            }
            if (!extraRevEdges.isEmpty()) {
                List<MethodKey> extraCallers = extraRevEdges.get(cur);
                if (extraCallers != null) {
                    for (MethodKey caller : extraCallers) {
                        if ((edgeFilter == null || edgeFilter.test(caller, cur)) && reachable.add(caller)) q.add(caller);
                    }
                }
            }
        }
        return reachable;
    }

    private static Set<String> transitiveSubtypes(String owner, Map<String, Set<String>> subtypes, Map<String, Set<String>> cache) {
        Set<String> cached = cache.get(owner);
        if (cached != null) return cached;
        Set<String> direct = subtypes.get(owner);
        if (direct == null || direct.isEmpty()) { cache.put(owner, Set.of()); return Set.of(); }
        Set<String> seen = new HashSet<>();
        Deque<String> q = new ArrayDeque<>(direct);
        while (!q.isEmpty()) {
            String sub = q.poll();
            if (!seen.add(sub)) continue;
            Set<String> next = subtypes.get(sub);
            if (next != null) q.addAll(next);
        }
        cache.put(owner, seen);
        return seen;
    }

    private static Map<MethodKey, Set<MethodKey>> expand(
            Map<MethodKey, Set<MethodKey>> edges, Map<String, Set<String>> subtypes,
            Set<MethodKey> allMethods, Set<MethodKey> asyncMethods,
            Map<String, Set<String>> transitiveSubtypesCache, Map<MethodKey, List<MethodKey>> overridesCache) {
        Map<MethodKey, Set<MethodKey>> out = HashMap.newHashMap(edges.size());
        for (var e : edges.entrySet()) {
            String callerOwner = e.getKey().owner;
            Set<MethodKey> rawTargets = e.getValue();
            Set<MethodKey> targets = HashSet.newHashSet(rawTargets.size());
            for (MethodKey t : rawTargets) {
                if (callerOwner.equals(t.owner) || !asyncMethods.contains(t)) targets.add(t);
                if (!subtypes.containsKey(t.owner)) continue;
                List<MethodKey> overrides = overridesCache.computeIfAbsent(t, key -> {
                    Set<String> allSubs = transitiveSubtypes(key.owner, subtypes, transitiveSubtypesCache);
                    List<MethodKey> found = null;
                    for (String sub : allSubs) {
                        MethodKey subMk = new MethodKey(sub, key.name, key.desc);
                        if (allMethods.contains(subMk)) {
                            if (found == null) found = new ArrayList<>();
                            found.add(subMk);
                        }
                    }
                    return found != null ? found : List.of();
                });
                for (MethodKey subMk : overrides) {
                    if (callerOwner.equals(subMk.owner) || !asyncMethods.contains(subMk)) targets.add(subMk);
                }
            }
            out.put(e.getKey(), targets);
        }
        return out;
    }

    private static Map<String, String> allReachableSinks(
            MethodKey start, Map<MethodKey, Set<MethodKey>> edges, Map<MethodKey, Set<MethodKey>> extraEdges,
            Set<MethodKey> canReachSink, Map<MethodKey, Set<String>> directSinks) {
        Map<String, String> found = new LinkedHashMap<>();
        Deque<MethodKey> q = new ArrayDeque<>();
        Map<MethodKey, MethodKey> parent = new HashMap<>();
        q.add(start);
        parent.put(start, null);
        while (!q.isEmpty()) {
            MethodKey cur = q.poll();
            Set<String> sinks = directSinks.getOrDefault(cur, Set.of());
            if (!sinks.isEmpty()) {
                List<String> path = new ArrayList<>();
                for (MethodKey n = cur; n != null; n = parent.get(n)) path.add(n.shortName());
                Collections.reverse(path);
                found.putIfAbsent(cur.shortName() + " " + new TreeSet<>(sinks), String.join(" -> ", path));
            }
            for (MethodKey next : edges.getOrDefault(cur, Set.of())) {
                if (canReachSink.contains(next) && !parent.containsKey(next)) { parent.put(next, cur); q.add(next); }
            }
            if (!extraEdges.isEmpty()) {
                for (MethodKey next : extraEdges.getOrDefault(cur, Set.of())) {
                    if (canReachSink.contains(next) && !parent.containsKey(next)) { parent.put(next, cur); q.add(next); }
                }
            }
        }
        return found;
    }

    private static Map<String, String> allReachableDbCalls(
            MethodKey start, Map<MethodKey, Set<MethodKey>> edges, Map<MethodKey, Set<MethodKey>> edgeOverrides,
            Set<MethodKey> canReachSink, Map<MethodKey, Set<String>> directDbCalls, Set<String> forbidden) {
        Map<String, String> found = new LinkedHashMap<>();
        Deque<MethodKey> q = new ArrayDeque<>();
        Map<MethodKey, MethodKey> parent = new HashMap<>();
        q.add(start);
        parent.put(start, null);
        while (!q.isEmpty()) {
            MethodKey cur = q.poll();
            Set<String> db = directDbCalls.getOrDefault(cur, Set.of());
            if (!Collections.disjoint(db, forbidden)) {
                Set<String> inter = new TreeSet<>(db);
                inter.retainAll(forbidden);
                List<String> path = new ArrayList<>();
                for (MethodKey n = cur; n != null; n = parent.get(n)) path.add(n.shortName());
                Collections.reverse(path);
                found.putIfAbsent(cur.shortName() + " -> Db." + inter, String.join(" -> ", path));
            }
            Set<MethodKey> nextTargets = (edgeOverrides != null && edgeOverrides.containsKey(cur))
                    ? edgeOverrides.get(cur) : edges.getOrDefault(cur, Set.of());
            for (MethodKey next : nextTargets) {
                if (canReachSink.contains(next) && !parent.containsKey(next)) { parent.put(next, cur); q.add(next); }
            }
        }
        return found;
    }
}
