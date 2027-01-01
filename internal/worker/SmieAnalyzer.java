import java.io.*;
import java.lang.classfile.*;
import java.lang.classfile.attribute.*;
import java.lang.classfile.constantpool.*;
import java.lang.classfile.instruction.*;
import java.lang.constant.ClassDesc;
import java.lang.constant.ConstantDesc;
import java.lang.constant.DirectMethodHandleDesc;
import java.lang.constant.MethodTypeDesc;
import java.lang.reflect.AccessFlag;
import java.lang.reflect.Method;
import java.nio.file.*;
import java.util.*;
import java.util.concurrent.*;
import java.util.jar.JarFile;
import java.util.regex.Pattern;

/**
 * Pure JDK 27 Class-File API static analyzer running in-process inside SmieWorker.
 * Zero external dependencies. Parallel across all modules and classes.
 *
 * Implements all 13 bytecode rules:
 *  1. security-self-invocation       (error)
 *  2. unused-symbol                  (warning)
 *  3. unused-injected-dependency     (warning)
 *  4. array-in-data-class            (warning)
 *  5. bigdecimal-double-constructor  (error)
 *  6. ignored-pure-return            (warning)
 *  7. equals-hashcode-mismatch       (warning)
 *  8. boxed-reference-equality       (warning)
 *  9. swallowed-interrupted-exception(warning)
 * 10. virtual-thread-pinning         (warning)
 * 11. unclosed-resource              (warning)
 * 12. unused-call-variable           (warning)
 * 13. duplicate-collection-arg       (warning)
 */
public final class SmieAnalyzer {

    // ===== Rule IDs =====
    private static final String R_SEC_SELF        = "security-self-invocation";
    private static final String R_UNUSED_SYM      = "unused-symbol";
    private static final String R_UNUSED_DEP      = "unused-injected-dependency";
    private static final String R_ARRAY_DATA      = "array-in-data-class";
    private static final String R_BD_DOUBLE       = "bigdecimal-double-constructor";
    private static final String R_IGNORED_PURE    = "ignored-pure-return";
    private static final String R_EQ_HASH         = "equals-hashcode-mismatch";
    private static final String R_BOXED_EQ        = "boxed-reference-equality";
    private static final String R_SWALLOWED_INT   = "swallowed-interrupted-exception";
    private static final String R_VT_PINNING      = "virtual-thread-pinning";
    private static final String R_UNCLOSED_RES    = "unclosed-resource";
    private static final String R_UNUSED_CALL_VAR = "unused-call-variable";
    private static final String R_DUP_COLL_ARG    = "duplicate-collection-arg";

    // ===== Spring & Security descriptors =====
    private static final String PRE_AUTHORIZE  = "Lorg/springframework/security/access/prepost/PreAuthorize;";
    private static final String POST_AUTHORIZE = "Lorg/springframework/security/access/prepost/PostAuthorize;";
    private static final String SECURED        = "Lorg/springframework/security/access/annotation/Secured;";
    private static final String ROLES_ALLOWED  = "Ljakarta/annotation/security/RolesAllowed;";

    private static final Set<String> SPRING_STEREOTYPE_ANNS = Set.of(
            "Lorg/springframework/stereotype/Component;",
            "Lorg/springframework/stereotype/Service;",
            "Lorg/springframework/stereotype/Repository;",
            "Lorg/springframework/stereotype/Controller;",
            "Lorg/springframework/web/bind/annotation/RestController;",
            "Lorg/springframework/context/annotation/Configuration;",
            "Lorg/springframework/boot/SpringBootConfiguration;",
            "Lorg/springframework/boot/autoconfigure/SpringBootApplication;",
            "Lorg/springframework/web/bind/annotation/ControllerAdvice;",
            "Lorg/springframework/web/bind/annotation/RestControllerAdvice;",
            "Lorg/springframework/boot/jackson/JacksonComponent;",
            "Lorg/springframework/boot/jackson/JsonComponent;",
            "Lorg/springframework/boot/context/properties/ConfigurationProperties;"
    );

    private static final Set<String> SPRING_BEAN_INJECTION_TARGET_ANNS = Set.of(
            "Lorg/springframework/stereotype/Component;",
            "Lorg/springframework/stereotype/Service;",
            "Lorg/springframework/stereotype/Repository;",
            "Lorg/springframework/stereotype/Controller;",
            "Lorg/springframework/web/bind/annotation/RestController;",
            "Lorg/springframework/context/annotation/Configuration;",
            "Lorg/springframework/web/bind/annotation/ControllerAdvice;",
            "Lorg/springframework/web/bind/annotation/RestControllerAdvice;"
    );

    private static final Set<String> ENTRY_POINT_CLASS_ANNS = Set.of(
            "Lorg/springframework/stereotype/Component;",
            "Lorg/springframework/stereotype/Service;",
            "Lorg/springframework/stereotype/Repository;",
            "Lorg/springframework/stereotype/Controller;",
            "Lorg/springframework/web/bind/annotation/RestController;",
            "Lorg/springframework/context/annotation/Configuration;",
            "Lorg/springframework/boot/SpringBootConfiguration;",
            "Lorg/springframework/boot/autoconfigure/SpringBootApplication;",
            "Lorg/springframework/web/bind/annotation/ControllerAdvice;",
            "Lorg/springframework/web/bind/annotation/RestControllerAdvice;",
            "Lorg/springframework/boot/context/properties/ConfigurationProperties;",
            "Lorg/springframework/boot/jackson/JacksonComponent;",
            "Lorg/springframework/boot/jackson/JsonComponent;",
            "Ljakarta/servlet/annotation/WebFilter;",
            "Ljakarta/servlet/annotation/WebServlet;",
            "Ljakarta/servlet/annotation/WebListener;",
            "Lorg/aspectj/lang/annotation/Aspect;",
            "Ljakarta/persistence/Entity;",
            "Ljakarta/persistence/Embeddable;",
            "Ljakarta/persistence/MappedSuperclass;",
            "Ljakarta/persistence/Converter;",
            "Lno/beint/riss/RissDocument;",
            "Lno/beint/riss/doc/Tag;",
            "Lno/beint/riss/doc/Operation;",
            "Lno/beint/riss/AgentOperation;"
    );

    private static final Set<String> ENTRY_POINT_METHOD_ANNS = Set.of(
            "Lorg/springframework/context/annotation/Bean;",
            "Lorg/springframework/scheduling/annotation/Scheduled;",
            "Lorg/springframework/scheduling/annotation/Async;",
            "Lorg/springframework/context/event/EventListener;",
            "Lorg/springframework/transaction/event/TransactionalEventListener;",
            "Ljakarta/annotation/PostConstruct;",
            "Ljakarta/annotation/PreDestroy;",
            "Ljavax/annotation/PostConstruct;",
            "Ljavax/annotation/PreDestroy;",
            "Lorg/springframework/web/bind/annotation/RequestMapping;",
            "Lorg/springframework/web/bind/annotation/GetMapping;",
            "Lorg/springframework/web/bind/annotation/PostMapping;",
            "Lorg/springframework/web/bind/annotation/PutMapping;",
            "Lorg/springframework/web/bind/annotation/PatchMapping;",
            "Lorg/springframework/web/bind/annotation/DeleteMapping;",
            "Lorg/springframework/web/bind/annotation/ExceptionHandler;",
            "Lorg/springframework/web/bind/annotation/ModelAttribute;",
            "Lorg/springframework/web/bind/annotation/InitBinder;",
            "Lorg/springframework/kafka/annotation/KafkaListener;",
            "Lorg/springframework/amqp/rabbit/annotation/RabbitListener;",
            "Lorg/springframework/jms/annotation/JmsListener;",
            "Lcom/fasterxml/jackson/annotation/JsonValue;",
            "Lcom/fasterxml/jackson/annotation/JsonCreator;",
            "Lcom/fasterxml/jackson/annotation/JsonProperty;",
            "Lcom/fasterxml/jackson/annotation/JsonGetter;",
            "Lcom/fasterxml/jackson/annotation/JsonSetter;",
            "Lcom/fasterxml/jackson/annotation/JsonAnyGetter;",
            "Lcom/fasterxml/jackson/annotation/JsonAnySetter;",
            "Ltools/jackson/annotation/JsonValue;",
            "Ltools/jackson/annotation/JsonCreator;",
            "Ltools/jackson/annotation/JsonProperty;",
            "Ltools/jackson/annotation/JsonGetter;",
            "Ltools/jackson/annotation/JsonSetter;",
            "Ltools/jackson/annotation/JsonAnyGetter;",
            "Ltools/jackson/annotation/JsonAnySetter;",
            "Lorg/junit/jupiter/api/Test;",
            "Lorg/junit/jupiter/params/ParameterizedTest;",
            "Lorg/junit/jupiter/api/BeforeEach;",
            "Lorg/junit/jupiter/api/AfterEach;",
            "Lorg/junit/jupiter/api/BeforeAll;",
            "Lorg/junit/jupiter/api/AfterAll;",
            "Lorg/jetbrains/annotations/VisibleForTesting;",
            "Lcom/google/common/annotations/VisibleForTesting;"
    );

    private static final Set<String> MAPPING_ANNS = Set.of(
            "Lorg/springframework/web/bind/annotation/RequestMapping;",
            "Lorg/springframework/web/bind/annotation/GetMapping;",
            "Lorg/springframework/web/bind/annotation/PostMapping;",
            "Lorg/springframework/web/bind/annotation/PutMapping;",
            "Lorg/springframework/web/bind/annotation/PatchMapping;",
            "Lorg/springframework/web/bind/annotation/DeleteMapping;"
    );

    private static final Set<String> GENERATED_ANNS = Set.of(
            "Ljakarta/annotation/Generated;",
            "Ljavax/annotation/processing/Generated;",
            "Ljavax/annotation/Generated;"
    );

    private static final Set<String> BOXED_NUMERIC_TYPES = Set.of(
            "java/lang/Integer",
            "java/lang/Long",
            "java/lang/Short",
            "java/lang/Byte",
            "java/lang/Double",
            "java/lang/Float",
            "java/math/BigDecimal",
            "java/math/BigInteger"
    );

    private static final Set<String> PURE_BIGDECIMAL_METHODS = Set.of(
            "add", "subtract", "multiply", "divide", "divideToIntegralValue", "remainder",
            "pow", "setScale", "negate", "abs", "plus", "min", "max",
            "movePointLeft", "movePointRight", "scaleByPowerOfTen", "stripTrailingZeros", "round", "ulp"
    );

    private static final Set<String> PURE_BIGINTEGER_METHODS = Set.of(
            "add", "subtract", "multiply", "divide", "remainder", "mod",
            "negate", "abs", "pow", "gcd", "min", "max", "not", "and", "or", "xor", "shiftLeft", "shiftRight"
    );

    private static final Set<String> PURE_STRING_METHODS = Set.of(
            "trim", "strip", "stripLeading", "stripTrailing", "replace", "replaceAll", "replaceFirst",
            "substring", "toLowerCase", "toUpperCase", "concat", "repeat", "indent"
    );

    private static final Set<String> JAVA_TIME_IMMUTABLE_TYPES = Set.of(
            "java/time/LocalDate",
            "java/time/LocalDateTime",
            "java/time/LocalTime",
            "java/time/Instant",
            "java/time/ZonedDateTime",
            "java/time/OffsetDateTime",
            "java/time/OffsetTime",
            "java/time/YearMonth",
            "java/time/Year",
            "java/time/Duration",
            "java/time/Period"
    );

    private static final Set<String> TRACKED_RESOURCE_CLASSES = Set.of(
            "java/io/FileInputStream",
            "java/io/FileOutputStream",
            "java/io/FileReader",
            "java/io/FileWriter",
            "java/io/RandomAccessFile",
            "java/util/zip/ZipFile",
            "java/util/jar/JarFile",
            "java/util/zip/ZipInputStream",
            "java/util/zip/ZipOutputStream",
            "java/util/zip/GZIPInputStream",
            "java/util/zip/GZIPOutputStream",
            "java/net/Socket",
            "java/net/ServerSocket",
            "java/sql/Connection",
            "java/sql/PreparedStatement",
            "java/sql/Statement",
            "java/sql/CallableStatement",
            "java/sql/ResultSet"
    );

    private static final Set<String> RESOURCE_WRAPPER_PREFIXES = Set.of(
            "java/io/Buffered",
            "java/io/InputStreamReader",
            "java/io/OutputStreamWriter",
            "java/io/DataInputStream",
            "java/io/DataOutputStream",
            "java/io/ObjectInputStream",
            "java/io/ObjectOutputStream",
            "java/io/PrintStream",
            "java/io/PrintWriter",
            "java/io/Pushback",
            "java/io/FilterInputStream",
            "java/io/FilterOutputStream",
            "java/io/LineNumberReader",
            "java/util/Scanner",
            "java/util/zip/ZipInputStream",
            "java/util/zip/ZipOutputStream",
            "java/util/zip/GZIPInputStream",
            "java/util/zip/GZIPOutputStream",
            "java/util/zip/InflaterInputStream",
            "java/util/zip/DeflaterOutputStream"
    );

    private static final Set<String> KOTLIN_SET_FACTORIES = Set.of(
            "setOf", "mutableSetOf", "linkedSetOf", "hashSetOf", "sortedSetOf"
    );

    private static final Set<String> KOTLIN_MAP_FACTORIES = Set.of(
            "mapOf", "mutableMapOf", "linkedMapOf", "hashMapOf", "sortedMapOf"
    );

    private static final Set<String> STANDARD_OBJECT_METHODS = Set.of(
            "equals", "hashCode", "toString", "compareTo", "clone", "finalize",
            "iterator", "close", "readObject", "writeObject", "readResolve", "writeReplace"
    );

    private static final Set<String> KOTLIN_SYNTHETIC_METHOD_NAMES = Set.of(
            "copy", "values", "valueOf", "getEntries", "box-impl", "unbox-impl",
            "constructor-impl", "equals-impl", "equals-impl0", "hashCode-impl", "toString-impl"
    );

    private static final Set<String> UNUSED_DEP_IGNORED_TYPES = Set.of(
            "Lorg/slf4j/Logger;",
            "Ljava/util/logging/Logger;",
            "Lorg/apache/commons/logging/Log;"
    );

    private static final Set<String> TRIVIAL_UNUSED_VAR_METHODS = Set.of(
            "next", "hasNext", "iterator", "get", "size", "length", "isEmpty", "isNotEmpty",
            "toString", "hashCode", "equals", "valueOf", "intValue", "longValue", "doubleValue",
            "floatValue", "booleanValue", "byteValue", "shortValue", "charValue",
            "entries", "getEntries", "values", "name", "ordinal", "getLogger", "getClass",
            "add", "put", "remove", "clear", "append", "close", "flush", "incrementAndGet",
            "decrementAndGet", "getAndIncrement", "getAndDecrement", "set", "compareAndSet",
            "addAndGet", "getAndAdd", "offer", "poll", "push", "pop", "register", "subscribe",
            "executeUpdate", "batchUpdate", "delete", "deleteById", "deleteAll", "mkdirs", "mkdir"
    );

    private static final Pattern INTERNAL_DESC_PAT = Pattern.compile("L([a-zA-Z0-9_/$]+);");
    private static final Pattern COMPONENT_METHOD_PAT = Pattern.compile("^component\\d+$");
    private static final Pattern GENERATED_CLASS_NAME_PAT = Pattern.compile(
            "(?:^|/)(?:Queries(?:_.*)?|VevQueries(?:_.*)?|ThimGenerated.*|ThimRoutes.*|RissGenerated.*|GeneratedMessages.*|I18nMessages.*|.*\\$\\$SpringCGLIB\\$\\$.*|.*\\$\\$FastClassBySpringCGLIB\\$\\$.*)$"
    );

    // ===== Data Model =====
    private record Finding(
            String rule,
            String severity,
            String module,
            String className,
            String sourceFile,
            int line,
            String symbol,
            String message
    ) {}

    private record ClassInput(String moduleId, String path, Set<String> generatedSourceNames) {}
    private record LoadedClass(String moduleId, byte[] bytes, Set<String> generatedSourceNames) {}
    private record MemberRef(String owner, String name, String desc) {}
    private record FieldKey(String name, String desc) {}
    private record MethodSig(String name, String desc) {}

    private record MethodInfo(
            String name,
            String desc,
            int flags,
            int firstLine,
            Set<String> annotations,
            List<String> directPreAuthorizeExprs,
            boolean hasAnySecurityAnn,
            boolean isTrivialAccessor,
            MemberRef trivialAccessorField,
            boolean isInlineMarker,
            Set<MemberRef> sameClassCalls,
            Set<String> instantiatedInnerClasses
    ) {}

    private record FieldInfo(
            String name,
            String desc,
            int flags,
            boolean hasConstantValue,
            Set<String> annotations,
            boolean assignedInInit,
            int initAssignLine
    ) {}

    private static final class ClassInfo {
        final String moduleId;
        final String internalName;
        final String sourceFile;
        final int flags;
        final int firstLine;
        final String superName;
        final List<String> interfaces;
        final boolean isGenerated;
        final boolean isKotlin;
        final boolean isDataClass;
        final boolean isRecord;
        final boolean isEnum;
        final boolean isAnnotation;
        final boolean isInterface;
        final boolean isAbstract;
        final boolean hasMain;
        final boolean isSpringBootApp;
        final Set<String> classAnnotations;
        final List<String> classDirectPreAuthorizeExprs;
        final Map<MethodSig, MethodInfo> methods;
        final Map<FieldKey, FieldInfo> fields;
        final Set<String> referencedClasses;
        final Set<String> referencedStringClasses;
        final Set<MemberRef> calledMethods;
        final Set<MemberRef> readFields;
        final Set<MemberRef> writtenFields;
        final Set<String> dtoReferencedTypes;
        final Set<String> lambdaTargetsToSameClass; // inner/lambda enclosing info

        ClassInfo(
                String moduleId, String internalName, String sourceFile, int flags, int firstLine,
                String superName, List<String> interfaces, boolean isGenerated, boolean isKotlin,
                boolean isDataClass, boolean isRecord, boolean isEnum, boolean isAnnotation,
                boolean isInterface, boolean isAbstract, boolean hasMain, boolean isSpringBootApp,
                Set<String> classAnnotations, List<String> classDirectPreAuthorizeExprs,
                Map<MethodSig, MethodInfo> methods, Map<FieldKey, FieldInfo> fields,
                Set<String> referencedClasses, Set<String> referencedStringClasses,
                Set<MemberRef> calledMethods, Set<MemberRef> readFields, Set<MemberRef> writtenFields,
                Set<String> dtoReferencedTypes, Set<String> lambdaTargetsToSameClass
        ) {
            this.moduleId = moduleId;
            this.internalName = internalName;
            this.sourceFile = sourceFile;
            this.flags = flags;
            this.firstLine = firstLine;
            this.superName = superName;
            this.interfaces = interfaces;
            this.isGenerated = isGenerated;
            this.isKotlin = isKotlin;
            this.isDataClass = isDataClass;
            this.isRecord = isRecord;
            this.isEnum = isEnum;
            this.isAnnotation = isAnnotation;
            this.isInterface = isInterface;
            this.isAbstract = isAbstract;
            this.hasMain = hasMain;
            this.isSpringBootApp = isSpringBootApp;
            this.classAnnotations = classAnnotations;
            this.classDirectPreAuthorizeExprs = classDirectPreAuthorizeExprs;
            this.methods = methods;
            this.fields = fields;
            this.referencedClasses = referencedClasses;
            this.referencedStringClasses = referencedStringClasses;
            this.calledMethods = calledMethods;
            this.readFields = readFields;
            this.writtenFields = writtenFields;
            this.dtoReferencedTypes = dtoReferencedTypes;
            this.lambdaTargetsToSameClass = lambdaTargetsToSameClass;
        }
    }

    // ===== Entry Point =====
    @SuppressWarnings("unchecked")
    public static String analyze(Map<String, Object> req) throws IOException {
        Set<String> enabledRules = new HashSet<>(asStringList(req.get("enabled_rules")));
        Set<String> scopeModules = new HashSet<>(asStringList(req.get("scope_modules")));
        Set<String> serviceClasses = new HashSet<>();
        for (String s : asStringList(req.get("service_classes"))) {
            serviceClasses.add(s.replace('.', '/'));
        }

        List<ClassInput> inputs = new ArrayList<>();
        Object modsObj = req.get("modules");
        if (modsObj instanceof List<?> modList) {
            for (Object item : modList) {
                if (!(item instanceof Map<?, ?> m)) continue;
                String modId = asString(m.get("id"));
                Set<String> genSrc = new HashSet<>(asStringList(m.get("generated_sources")));
                for (String p : asStringList(m.get("class_inputs"))) {
                    inputs.add(new ClassInput(modId, p, genSrc));
                }
            }
        }

        // 1. Load all class bytes in parallel
        List<LoadedClass> loaded = loadAllClasses(inputs);

        // 2. Pass 1: parallel parse + intraprocedural rules + compact ClassInfo extraction
        List<Finding> findings = Collections.synchronizedList(new ArrayList<>());
        Map<String, ClassInfo> classes = new ConcurrentHashMap<>(Math.max(16, loaded.size()));

        try {
            loaded.parallelStream().forEach(lc -> {
                try {
                    ClassFile cf = ClassFile.of();
                    ClassModel model = cf.parse(lc.bytes());
                    String internalName = model.thisClass().asInternalName();
                    if (internalName.equals("module-info") || internalName.endsWith("/package-info")) return;

                    boolean inScope = scopeModules.isEmpty() || scopeModules.contains(lc.moduleId());
                    ClassInfo ci = parseAndAnalyzeSingleClass(model, lc.moduleId(), lc.generatedSourceNames(), inScope, enabledRules, findings);
                    classes.putIfAbsent(internalName, ci);
                } catch (Throwable ignored) {
                    // Malformed or unsupported classfile version; skip gracefully
                }
            });
        } catch (UncheckedIOException e) {
            throw e.getCause();
        }

        // 3. Pass 2: whole-program / cross-class rules
        if (enabledRules.contains(R_SEC_SELF)) {
            runSecuritySelfInvocation(classes, scopeModules, findings);
        }
        Set<String> reportedUnusedDeps = Collections.emptySet();
        if (enabledRules.contains(R_UNUSED_DEP)) {
            reportedUnusedDeps = runUnusedInjectedDependency(classes, scopeModules, findings);
        }
        if (enabledRules.contains(R_UNUSED_SYM)) {
            runUnusedSymbol(classes, serviceClasses, reportedUnusedDeps, scopeModules, findings);
        }

        // 4. Serialize JSON result
        return serializeResult(classes.size(), findings);
    }

    private static List<LoadedClass> loadAllClasses(List<ClassInput> inputs) throws IOException {
        try {
            return inputs.parallelStream().flatMap(ci -> {
                File f = new File(ci.path());
                if (!f.exists()) return java.util.stream.Stream.empty();
                List<LoadedClass> list = new ArrayList<>();
                try {
                    if (f.isDirectory()) {
                        try (var walk = Files.walk(f.toPath())) {
                            for (Path p : (Iterable<Path>) walk.filter(Files::isRegularFile)
                                    .filter(x -> x.getFileName().toString().endsWith(".class"))::iterator) {
                                list.add(new LoadedClass(ci.moduleId(), Files.readAllBytes(p), ci.generatedSourceNames()));
                            }
                        }
                    } else if (f.isFile() && f.getName().endsWith(".jar")) {
                        try (var jar = new JarFile(f)) {
                            var entries = jar.stream()
                                    .filter(e -> !e.isDirectory() && e.getName().endsWith(".class"))
                                    .toList();
                            for (var e : entries) {
                                // Skip fat-jar nested libraries
                                if (e.getName().startsWith("BOOT-INF/lib/") || e.getName().startsWith("META-INF/versions/")) {
                                    continue;
                                }
                                try (var in = jar.getInputStream(e)) {
                                    list.add(new LoadedClass(ci.moduleId(), in.readAllBytes(), ci.generatedSourceNames()));
                                }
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

    // ===== Pass 1: Single-Class Parsing + Intraprocedural Analysis =====
    private static ClassInfo parseAndAnalyzeSingleClass(
            ClassModel model,
            String moduleId,
            Set<String> generatedSourceNames,
            boolean inScope,
            Set<String> enabledRules,
            List<Finding> findings
    ) {
        String owner = model.thisClass().asInternalName();
        int flags = model.flags().flagsMask();
        String sourceFile = model.findAttribute(Attributes.sourceFile())
                .map(sf -> sf.sourceFile().stringValue())
                .orElse("");
        String superName = model.superclass().map(ClassEntry::asInternalName).orElse("java/lang/Object");
        List<String> interfaces = new ArrayList<>(model.interfaces().size());
        for (var iface : model.interfaces()) interfaces.add(iface.asInternalName());

        Set<String> classAnns = new HashSet<>();
        List<String> classPreAuthExprs = new ArrayList<>();
        boolean hasGeneratedAnn = false;
        boolean isKotlin = false;
        boolean isSpringBootApp = false;

        var classRva = model.findAttribute(Attributes.runtimeVisibleAnnotations()).orElse(null);
        if (classRva != null) {
            for (var ann : classRva.annotations()) {
                String d = ann.classSymbol().descriptorString();
                classAnns.add(d);
                if (d.equals("Lkotlin/Metadata;")) isKotlin = true;
                if (GENERATED_ANNS.contains(d)) hasGeneratedAnn = true;
                if (d.equals("Lorg/springframework/boot/autoconfigure/SpringBootApplication;")) isSpringBootApp = true;
                if (d.equals(PRE_AUTHORIZE)) {
                    String v = firstStringElem(ann, "value");
                    if (v != null && !v.isBlank()) classPreAuthExprs.add(v);
                }
            }
        }
        var classRia = model.findAttribute(Attributes.runtimeInvisibleAnnotations()).orElse(null);
        if (classRia != null) {
            for (var ann : classRia.annotations()) {
                String d = ann.classSymbol().descriptorString();
                classAnns.add(d);
                if (GENERATED_ANNS.contains(d)) hasGeneratedAnn = true;
            }
        }

        boolean isGenerated = hasGeneratedAnn
                || (!sourceFile.isEmpty() && generatedSourceNames.contains(sourceFile))
                || GENERATED_CLASS_NAME_PAT.matcher(owner).find()
                || owner.contains("/generated/");
        boolean isRecord = "java/lang/Record".equals(superName);
        boolean isEnum = (flags & ClassFile.ACC_ENUM) != 0 || "java/lang/Enum".equals(superName);
        boolean isAnnotation = (flags & ClassFile.ACC_ANNOTATION) != 0;
        boolean isInterface = (flags & ClassFile.ACC_INTERFACE) != 0;
        boolean isAbstract = (flags & ClassFile.ACC_ABSTRACT) != 0;
        boolean isSyntheticClass = (flags & ClassFile.ACC_SYNTHETIC) != 0;

        // Collect constant-pool class & string references
        Set<String> refClasses = new HashSet<>();
        Set<String> refStringClasses = new HashSet<>();
        for (PoolEntry entry : model.constantPool()) {
            if (entry instanceof ClassEntry ce) {
                String cn = ce.asInternalName();
                if (cn.startsWith("[")) {
                    var m = INTERNAL_DESC_PAT.matcher(cn);
                    while (m.find()) refClasses.add(m.group(1));
                } else if (!cn.equals(owner)) {
                    refClasses.add(cn);
                }
            } else if (entry instanceof Utf8Entry ue) {
                String s = ue.stringValue();
                if (s.indexOf('L') >= 0 && s.indexOf(';') >= 0 && s.indexOf('/') >= 0) {
                    var m = INTERNAL_DESC_PAT.matcher(s);
                    while (m.find()) {
                        String g = m.group(1);
                        if (!g.equals(owner)) refClasses.add(g);
                    }
                }
            } else if (entry instanceof StringEntry se) {
                String s = se.stringValue();
                if (s.length() >= 5 && s.indexOf('.') > 0 && s.indexOf(' ') < 0 && Character.isLowerCase(s.charAt(0))) {
                    refStringClasses.add(s.replace('.', '/'));
                }
            }
        }

        // Collect fields
        Map<FieldKey, FieldInfo> fields = new LinkedHashMap<>();
        Map<FieldKey, Set<String>> fieldAnnsMap = new HashMap<>();
        Map<FieldKey, Boolean> fieldAssignedInInit = new HashMap<>();
        Map<FieldKey, Integer> fieldInitLine = new HashMap<>();
        List<FieldKey> arrayInstanceFields = new ArrayList<>();
        for (var f : model.fields()) {
            String fname = f.fieldName().stringValue();
            String fdesc = f.fieldType().stringValue();
            int fflags = f.flags().flagsMask();
            boolean hasConst = f.findAttribute(Attributes.constantValue()).isPresent();
            Set<String> fanns = new HashSet<>();
            f.findAttribute(Attributes.runtimeVisibleAnnotations()).ifPresent(rva -> {
                for (var a : rva.annotations()) fanns.add(a.classSymbol().descriptorString());
            });
            f.findAttribute(Attributes.runtimeInvisibleAnnotations()).ifPresent(ria -> {
                for (var a : ria.annotations()) fanns.add(a.classSymbol().descriptorString());
            });
            FieldKey fk = new FieldKey(fname, fdesc);
            fieldAnnsMap.put(fk, fanns);
            fields.put(fk, new FieldInfo(fname, fdesc, fflags, hasConst, fanns, false, 0));
            if ((fflags & ClassFile.ACC_STATIC) == 0 && (fflags & ClassFile.ACC_SYNTHETIC) == 0 && fdesc.startsWith("[")) {
                arrayInstanceFields.add(fk);
            }
        }

        // Check Kotlin data class markers & equals/hashCode
        boolean hasCopyDefault = false;
        boolean hasComponent1 = false;
        boolean hasEquals = false;
        boolean hasHashCode = false;
        int equalsLine = 0;
        int hashCodeLine = 0;
        boolean equalsUsesArraysEquals = false;
        boolean equalsUsesIntrinsicsAreEqualOnArray = false;
        boolean hashCodeUsesArraysHashCode = false;
        boolean hashCodeUsesObjectHashCodeOnArray = false;
        boolean hasMain = false;
        int classFirstLine = Integer.MAX_VALUE;

        Set<MemberRef> calledMethods = new HashSet<>();
        Set<MemberRef> readFields = new HashSet<>();
        Set<MemberRef> writtenFields = new HashSet<>();
        Set<String> dtoReferencedTypes = new HashSet<>();
        Set<String> lambdaTargets = new HashSet<>();
        Map<MethodSig, MethodInfo> methods = new LinkedHashMap<>();

        boolean runLocalRules = inScope && !isGenerated && !isSyntheticClass;

        for (var method : model.methods()) {
            String mname = method.methodName().stringValue();
            String mdesc = method.methodType().stringValue();
            int mflags = method.flags().flagsMask();
            boolean isSyntheticMethod = (mflags & (ClassFile.ACC_SYNTHETIC | ClassFile.ACC_BRIDGE)) != 0;

            if (mname.equals("copy$default")) hasCopyDefault = true;
            if (mname.equals("component1") && mdesc.startsWith("()")) hasComponent1 = true;
            if (mname.equals("main") && (mflags & ClassFile.ACC_STATIC) != 0
                    && (mdesc.equals("([Ljava/lang/String;)V") || mdesc.equals("()V"))) {
                hasMain = true;
            }

            Set<String> mAnns = new HashSet<>();
            List<String> mPreAuth = new ArrayList<>();
            boolean hasSecAnn = false;
            boolean isMappingMethod = false;
            var mRva = method.findAttribute(Attributes.runtimeVisibleAnnotations()).orElse(null);
            if (mRva != null) {
                for (var ann : mRva.annotations()) {
                    String d = ann.classSymbol().descriptorString();
                    mAnns.add(d);
                    if (MAPPING_ANNS.contains(d)) isMappingMethod = true;
                    if (d.equals(PRE_AUTHORIZE)) {
                        hasSecAnn = true;
                        String v = firstStringElem(ann, "value");
                        if (v != null && !v.isBlank()) mPreAuth.add(v);
                    } else if (d.equals(POST_AUTHORIZE) || d.equals(SECURED) || d.equals(ROLES_ALLOWED)) {
                        hasSecAnn = true;
                    }
                }
            }
            var mRia = method.findAttribute(Attributes.runtimeInvisibleAnnotations()).orElse(null);
            if (mRia != null) {
                for (var ann : mRia.annotations()) mAnns.add(ann.classSymbol().descriptorString());
            }

            // Controller mapping parameter/return types are DTOs (serialized/deserialized by Spring/Jackson/Thim)
            if (isMappingMethod) {
                collectTypesFromMethodDesc(method, dtoReferencedTypes);
            }

            int mFirstLine = 0;
            boolean isTrivialAccessor = false;
            MemberRef trivialAccessorField = null;
            boolean isInlineMarker = false;
            Set<MemberRef> sameClassCalls = new HashSet<>();
            Set<String> instantiatedInner = new HashSet<>();

            var codeOpt = method.code();
            if (codeOpt.isPresent()) {
                CodeModel code = codeOpt.get();
                List<CodeElement> elements = code.elementList();
                mFirstLine = findFirstLine(elements);
                if (mFirstLine > 0 && mFirstLine < classFirstLine) classFirstLine = mFirstLine;

                if (!isSyntheticMethod && (mflags & ClassFile.ACC_ABSTRACT) == 0) {
                    if (mname.equals("equals") && mdesc.equals("(Ljava/lang/Object;)Z")) {
                        hasEquals = true;
                        equalsLine = mFirstLine;
                    } else if (mname.equals("hashCode") && mdesc.equals("()I")) {
                        hasHashCode = true;
                        hashCodeLine = mFirstLine;
                    }
                }

                trivialAccessorField = findTrivialPropertyAccessorField(owner, mname, mflags, elements);
                isTrivialAccessor = trivialAccessorField != null;

                // Scan code elements for cross-class refs, init field assignments, same-class calls, array equals/hashCode
                int curLine = mFirstLine;
                boolean sawArrayFieldGet = false;
                for (int i = 0; i < elements.size(); i++) {
                    CodeElement el = elements.get(i);
                    if (el instanceof LineNumber ln) {
                        curLine = ln.line();
                        continue;
                    }
                    if (el instanceof LocalVariable lv) {
                        if (lv.name().stringValue().startsWith("$i$f$")) {
                            isInlineMarker = true;
                        }
                        continue;
                    }
                    if (el instanceof FieldInstruction fi) {
                        String fo = fi.owner().asInternalName();
                        String fn = fi.name().stringValue();
                        String fd = fi.type().stringValue();
                        Opcode op = fi.opcode();
                        if (op == Opcode.GETFIELD || op == Opcode.GETSTATIC) {
                            readFields.add(new MemberRef(fo, fn, fd));
                            if ((mname.equals("equals") || mname.equals("hashCode")) && fo.equals(owner) && fd.startsWith("[")) {
                                sawArrayFieldGet = true;
                            }
                        } else if (op == Opcode.PUTFIELD || op == Opcode.PUTSTATIC) {
                            writtenFields.add(new MemberRef(fo, fn, fd));
                            if (mname.equals("<init>") && op == Opcode.PUTFIELD && fo.equals(owner)) {
                                FieldKey fk = new FieldKey(fn, fd);
                                fieldAssignedInInit.put(fk, Boolean.TRUE);
                                fieldInitLine.putIfAbsent(fk, curLine > 0 ? curLine : mFirstLine);
                            }
                        }
                    } else if (el instanceof InvokeInstruction inv) {
                        String to = inv.owner().asInternalName();
                        String tn = inv.name().stringValue();
                        String td = inv.type().stringValue();
                        MemberRef ref = new MemberRef(to, tn, td);
                        calledMethods.add(ref);
                        if (to.equals(owner)) {
                            sameClassCalls.add(ref);
                        } else if (tn.equals("<init>") && to.startsWith(owner + "$")) {
                            instantiatedInner.add(to);
                        }
                        if (to.equals("kotlin/jvm/internal/InlineMarker")
                                || (to.equals("kotlin/jvm/internal/Intrinsics") && tn.equals("reifiedOperationMarker"))) {
                            isInlineMarker = true;
                        }
                        // Track Jackson/RestClient deserialized types
                        if ((to.contains("ObjectMapper") || to.contains("JsonMapper") || to.contains("RestClient$ResponseSpec"))
                                && (tn.equals("readValue") || tn.equals("treeToValue") || tn.equals("convertValue") || tn.equals("body") || tn.equals("toEntity"))) {
                            collectConstantClassFromPrev(elements, i, dtoReferencedTypes);
                        }
                        // Track array-in-data-class equals/hashCode patterns
                        if (mname.equals("equals") && mdesc.equals("(Ljava/lang/Object;)Z")) {
                            if ((to.equals("java/util/Arrays") && (tn.equals("equals") || tn.equals("deepEquals")))
                                    || (to.equals("java/security/MessageDigest") && tn.equals("isEqual"))) {
                                equalsUsesArraysEquals = true;
                            } else if (sawArrayFieldGet && to.equals("kotlin/jvm/internal/Intrinsics") && tn.equals("areEqual")) {
                                equalsUsesIntrinsicsAreEqualOnArray = true;
                            }
                        } else if (mname.equals("hashCode") && mdesc.equals("()I")) {
                            if (to.equals("java/util/Arrays") && (tn.equals("hashCode") || tn.equals("deepHashCode"))) {
                                hashCodeUsesArraysHashCode = true;
                            } else if (sawArrayFieldGet && ((to.equals("java/lang/Object") && tn.equals("hashCode"))
                                    || (to.equals("java/lang/System") && tn.equals("identityHashCode")))) {
                                hashCodeUsesObjectHashCodeOnArray = true;
                            }
                        }
                    } else if (el instanceof InvokeDynamicInstruction indy) {
                        for (var arg : indy.bootstrapArgs()) {
                            if (arg instanceof DirectMethodHandleDesc dmh) {
                                String dmhOwner = descToInternal(dmh.owner().descriptorString());
                                if (dmhOwner != null) {
                                    MemberRef ref = new MemberRef(dmhOwner, dmh.methodName(), dmh.lookupDescriptor());
                                    calledMethods.add(ref);
                                    if (dmhOwner.equals(owner)) {
                                        sameClassCalls.add(ref);
                                        lambdaTargets.add(dmh.methodName() + dmh.lookupDescriptor());
                                    }
                                }
                            }
                        }
                    }
                }

                // Run intraprocedural bytecode rules (5, 6, 8, 9, 10, 11, 12, 13)
                if (runLocalRules && !isSyntheticMethod) {
                    analyzeMethodBody(
                            moduleId, owner, sourceFile, mname, mdesc, mflags, mFirstLine,
                            code, elements, enabledRules, findings
                    );
                }
            }

            methods.put(new MethodSig(mname, mdesc), new MethodInfo(
                    mname, mdesc, mflags, mFirstLine, mAnns, mPreAuth, hasSecAnn,
                    isTrivialAccessor, trivialAccessorField, isInlineMarker, sameClassCalls, instantiatedInner
            ));
        }

        // Update FieldInfo with <init> assignment info
        for (var entry : fieldAssignedInInit.entrySet()) {
            FieldInfo old = fields.get(entry.getKey());
            if (old != null) {
                fields.put(entry.getKey(), new FieldInfo(
                        old.name, old.desc, old.flags, old.hasConstantValue, old.annotations,
                        true, fieldInitLine.getOrDefault(entry.getKey(), 0)
                ));
            }
        }

        boolean isDataClass = isKotlin && (hasCopyDefault || (hasComponent1 && hasEquals && hasHashCode));
        int finalFirstLine = classFirstLine == Integer.MAX_VALUE ? 0 : classFirstLine;

        // Rule 4: array-in-data-class
        if (runLocalRules && enabledRules.contains(R_ARRAY_DATA)
                && isDataClass && !arrayInstanceFields.isEmpty()) {
            boolean badEquals = equalsUsesIntrinsicsAreEqualOnArray && !equalsUsesArraysEquals;
            boolean badHash = hashCodeUsesObjectHashCodeOnArray && !hashCodeUsesArraysHashCode;
            if (badEquals || badHash) {
                List<String> arrNames = new ArrayList<>();
                for (FieldKey fk : arrayInstanceFields) {
                    arrNames.add(fk.name() + ": " + prettyType(fk.desc()));
                }
                String what = (badEquals && badHash) ? "equals() and hashCode()" : (badEquals ? "equals()" : "hashCode()");
                findings.add(new Finding(
                        R_ARRAY_DATA, "warning", moduleId, owner, sourceFile, finalFirstLine,
                        owner.replace('/', '.'),
                        "Kotlin data class has array property (" + String.join(", ", arrNames)
                                + ") with compiler-generated " + what + " using reference identity instead of contentEquals/contentHashCode"
                ));
            }
        }

        // Rule 7: equals-hashcode-mismatch
        if (runLocalRules && enabledRules.contains(R_EQ_HASH)
                && !isInterface && !isAnnotation && !isEnum && !isAbstract && !owner.contains("$")
                && (hasEquals != hasHashCode)) {
            if (hasEquals) {
                findings.add(new Finding(
                        R_EQ_HASH, "warning", moduleId, owner, sourceFile, equalsLine > 0 ? equalsLine : finalFirstLine,
                        owner.replace('/', '.') + ".equals",
                        "Class overrides equals(Object) without overriding hashCode()"
                ));
            } else {
                findings.add(new Finding(
                        R_EQ_HASH, "warning", moduleId, owner, sourceFile, hashCodeLine > 0 ? hashCodeLine : finalFirstLine,
                        owner.replace('/', '.') + ".hashCode",
                        "Class overrides hashCode() without overriding equals(Object)"
                ));
            }
        }

        return new ClassInfo(
                moduleId, owner, sourceFile, flags, finalFirstLine,
                superName, interfaces, isGenerated, isKotlin, isDataClass, isRecord, isEnum,
                isAnnotation, isInterface, isAbstract, hasMain, isSpringBootApp,
                classAnns, classPreAuthExprs, methods, fields,
                refClasses, refStringClasses, calledMethods, readFields, writtenFields,
                dtoReferencedTypes, lambdaTargets
        );
    }

    // ===== Intraprocedural Method Analyzer (Rules 5, 6, 8, 9, 10, 11, 12, 13) =====
    private static final class Val {
        static final Val UNKNOWN = new Val("UNKNOWN", false, null, null, -1, -1, null);
        static final Val PRIM = new Val("PRIM", false, null, null, -1, -1, null);
        static final Val WIDE = new Val("WIDE", true, null, null, -1, -1, null);
        static final Val NULL = new Val("NULL", false, null, null, -1, -1, null);

        final String type;
        final boolean wide;
        final String constKey;
        final String pairKey;
        final int resourceId;
        final int arrayId;
        final String callOrigin;

        Val(String type, boolean wide, String constKey, String pairKey, int resourceId, int arrayId, String callOrigin) {
            this.type = type;
            this.wide = wide;
            this.constKey = constKey;
            this.pairKey = pairKey;
            this.resourceId = resourceId;
            this.arrayId = arrayId;
            this.callOrigin = callOrigin;
        }

        static Val ofType(String t) {
            if (t == null) return UNKNOWN;
            if (t.equals("J") || t.equals("D")) return WIDE;
            if (t.length() == 1) return PRIM;
            return new Val(t, false, null, null, -1, -1, null);
        }

        static Val ofConst(String t, boolean wide, String constKey) {
            return new Val(t, wide, constKey, null, -1, -1, null);
        }

        static Val ofResource(String t, int resId) {
            return new Val(t, false, null, null, resId, -1, null);
        }

        static Val ofArray(String t, int arrId) {
            return new Val(t, false, null, null, -1, arrId, null);
        }

        Val withCallOrigin(String origin) {
            return new Val(type, wide, constKey, pairKey, resourceId, arrayId, origin);
        }

        Val withPairKey(String pk) {
            return new Val(type, wide, constKey, pk, resourceId, arrayId, callOrigin);
        }
    }

    private static final class TrackedResource {
        final int id;
        final String typeName;
        final int line;
        boolean handled;

        TrackedResource(int id, String typeName, int line) {
            this.id = id;
            this.typeName = typeName;
            this.line = line;
        }
    }

    private static final class TrackedArray {
        final int id;
        final Map<Integer, String> elemConst = new LinkedHashMap<>();
        final Map<Integer, Integer> elemLine = new HashMap<>();
        boolean tainted; // branch/loop during array construction -> skip duplicate reporting

        TrackedArray(int id) { this.id = id; }
    }

    private record StoreRecord(int elemIdx, int slot, String callOrigin, int line) {}

    private static final class FrameState {
        final List<Val> stack;
        final Map<Integer, Val> locals;

        FrameState(List<Val> stack, Map<Integer, Val> locals) {
            this.stack = new ArrayList<>(stack);
            this.locals = new HashMap<>(locals);
        }
    }

    private static void analyzeMethodBody(
            String moduleId,
            String owner,
            String sourceFile,
            String methodName,
            String methodDesc,
            int methodFlags,
            int methodFirstLine,
            CodeModel code,
            List<CodeElement> elements,
            Set<String> enabledRules,
            List<Finding> findings
    ) {
        boolean checkBdDouble   = enabledRules.contains(R_BD_DOUBLE);
        boolean checkPure       = enabledRules.contains(R_IGNORED_PURE);
        boolean checkBoxedEq    = enabledRules.contains(R_BOXED_EQ);
        boolean checkIntEx      = enabledRules.contains(R_SWALLOWED_INT);
        boolean checkVtPin      = enabledRules.contains(R_VT_PINNING);
        boolean checkUnclosed   = enabledRules.contains(R_UNCLOSED_RES);
        boolean checkUnusedVar  = enabledRules.contains(R_UNUSED_CALL_VAR);
        boolean checkDupColl    = enabledRules.contains(R_DUP_COLL_ARG);

        if (!checkBdDouble && !checkPure && !checkBoxedEq && !checkIntEx
                && !checkVtPin && !checkUnclosed && !checkUnusedVar && !checkDupColl) {
            return;
        }

        // Index labels and build local variable name table
        Map<Label, Integer> labelToIdx = new HashMap<>();
        List<LocalVariable> localVars = new ArrayList<>();
        for (int i = 0; i < elements.size(); i++) {
            CodeElement el = elements.get(i);
            if (el instanceof LabelTarget lt) {
                labelToIdx.put(lt.label(), i);
            } else if (el instanceof LocalVariable lv) {
                localVars.add(lv);
            }
        }

        // Rule 9: swallowed-interrupted-exception
        if (checkIntEx && !code.exceptionHandlers().isEmpty()) {
            checkSwallowedInterruptedException(
                    moduleId, owner, sourceFile, methodName, methodFirstLine,
                    code, elements, labelToIdx, findings
            );
        }

        // Prepare stack/local simulator
        boolean needSim = checkBoxedEq || checkUnclosed || checkUnusedVar || checkDupColl;
        Deque<Val> stack = new ArrayDeque<>();
        Map<Integer, Val> locals = new HashMap<>();
        int paramEndSlot = 0;
        {
            int slot = 0;
            if ((methodFlags & ClassFile.ACC_STATIC) == 0) {
                locals.put(0, Val.ofType(owner));
                slot = 1;
            }
            MethodTypeDesc mtd = MethodTypeDesc.ofDescriptor(methodDesc);
            for (ClassDesc p : mtd.parameterList()) {
                String pd = p.descriptorString();
                String in = descToInternal(pd);
                locals.put(slot, in != null ? Val.ofType(in) : Val.ofType(pd));
                slot += (pd.equals("J") || pd.equals("D")) ? 2 : 1;
            }
            paramEndSlot = slot;
        }

        Map<Label, FrameState> savedFrames = new HashMap<>();
        Map<Label, String> exceptionHandlerTypes = new HashMap<>();
        for (var ex : code.exceptionHandlers()) {
            String ct = ex.catchType().map(ClassEntry::asInternalName).orElse("java/lang/Throwable");
            exceptionHandlerTypes.putIfAbsent(ex.handler(), ct);
        }

        List<TrackedResource> resources = new ArrayList<>();
        List<TrackedArray> arrays = new ArrayList<>();
        List<StoreRecord> callStores = new ArrayList<>();
        boolean methodCallsCloseFinally = false;
        boolean methodSynchronized = (methodFlags & ClassFile.ACC_SYNCHRONIZED) != 0;
        int monitorDepth = methodSynchronized ? 1 : 0;
        Set<String> reportedPinningLines = new HashSet<>();
        boolean isSuspendMethod = methodDesc.contains("Lkotlin/coroutines/Continuation;");
        boolean isKotlinDefaultOrAccessor = methodName.contains("$");
        boolean fallthroughDead = false;
        int curLine = methodFirstLine;

        for (int i = 0; i < elements.size(); i++) {
            CodeElement el = elements.get(i);
            if (el instanceof LineNumber ln) {
                curLine = ln.line();
                continue;
            }
            if (el instanceof LocalVariable || el instanceof LocalVariableType || el instanceof CharacterRange) {
                continue;
            }
            if (el instanceof LabelTarget lt) {
                // Any control flow label inside active array init marks arrays tainted
                for (TrackedArray ta : arrays) {
                    if (!ta.elemConst.isEmpty()) ta.tainted = true;
                }
                if (needSim) {
                    String catchType = exceptionHandlerTypes.get(lt.label());
                    FrameState saved = savedFrames.get(lt.label());
                    if (catchType != null) {
                        stack.clear();
                        stack.push(Val.ofType(catchType));
                        if (saved != null) mergeLocals(locals, saved.locals);
                    } else if (fallthroughDead) {
                        stack.clear();
                        if (saved != null) {
                            for (int k = saved.stack.size() - 1; k >= 0; k--) stack.push(saved.stack.get(k));
                            locals.clear();
                            locals.putAll(saved.locals);
                        }
                    } else if (saved != null) {
                        mergeFrame(stack, locals, saved);
                    }
                    fallthroughDead = false;
                }
                continue;
            }

            if (el instanceof MonitorInstruction mi) {
                if (mi.opcode() == Opcode.MONITORENTER) {
                    monitorDepth++;
                } else if (mi.opcode() == Opcode.MONITOREXIT) {
                    // Only decrement if not inside synthetic exception-handler monitorexit
                    if (monitorDepth > (methodSynchronized ? 1 : 0)) {
                        // Heuristic: check if followed immediately by ATHROW (synthetic unwind)
                        if (!isFollowedByAthrow(elements, i)) {
                            monitorDepth--;
                        }
                    }
                }
                if (needSim) pop1(stack);
                continue;
            }

            if (el instanceof InvokeInstruction inv) {
                String to = inv.owner().asInternalName();
                String tn = inv.name().stringValue();
                String td = inv.type().stringValue();

                // Rule 5: bigdecimal-double-constructor
                if (checkBdDouble && to.equals("java/math/BigDecimal") && tn.equals("<init>") && td.equals("(D)V")) {
                    findings.add(new Finding(
                            R_BD_DOUBLE, "error", moduleId, owner, sourceFile, curLine,
                            owner.replace('/', '.') + "." + methodName,
                            "BigDecimal(double) introduces binary floating-point imprecision; use BigDecimal.valueOf(double) or BigDecimal(String)"
                    ));
                }

                // Rule 6: ignored-pure-return
                if (checkPure && isPureImmutableCall(to, tn, td) && isReturnValuePopped(elements, i)) {
                    String simpleOwner = to.substring(to.lastIndexOf('/') + 1);
                    findings.add(new Finding(
                            R_IGNORED_PURE, "warning", moduleId, owner, sourceFile, curLine,
                            owner.replace('/', '.') + "." + methodName,
                            "Return value of pure immutable method " + simpleOwner + "." + tn + "() is ignored"
                    ));
                }

                // Rule 10: virtual-thread-pinning
                if (checkVtPin && monitorDepth > 0 && isBlockingSynchronizedCall(to, tn)) {
                    String sink = to.substring(to.lastIndexOf('/') + 1) + "." + tn;
                    String dedupKey = curLine + ":" + sink;
                    if (reportedPinningLines.add(dedupKey)) {
                        findings.add(new Finding(
                                R_VT_PINNING, "warning", moduleId, owner, sourceFile, curLine,
                                owner.replace('/', '.') + "." + methodName,
                                "Blocking operation " + sink + "() invoked inside synchronized block/method (risks virtual-thread pinning / lock contention)"
                        ));
                    }
                }

                // Rule 11: CloseableKt.closeFinally / AutoCloseableKt.closeFinally
                if (checkUnclosed && ((to.equals("kotlin/io/CloseableKt") || to.equals("kotlin/jdk7/AutoCloseableKt"))
                        && tn.equals("closeFinally"))) {
                    methodCallsCloseFinally = true;
                }

                // Stack simulation for invoke
                if (needSim) {
                    MethodTypeDesc mtd = inv.typeSymbol();
                    int pcount = mtd.parameterCount();
                    Val[] args = new Val[pcount];
                    for (int a = pcount - 1; a >= 0; a--) {
                        args[a] = pop1(stack);
                    }
                    Val receiver = (inv.opcode() != Opcode.INVOKESTATIC) ? pop1(stack) : null;

                    // Rule 11 tracking on invoke
                    if (checkUnclosed) {
                        if (tn.equals("close") && pcount == 0 && receiver != null && receiver.resourceId >= 0) {
                            resources.get(receiver.resourceId).handled = true;
                        }
                        if (tn.equals("<init>") && receiver != null) {
                            // If a wrapper constructor wraps a tracked resource, tie wrapper -> same resourceId
                            int wrappedRes = -1;
                            for (Val arg : args) {
                                if (arg.resourceId >= 0) {
                                    wrappedRes = arg.resourceId;
                                    break;
                                }
                            }
                            if (wrappedRes >= 0) {
                                if (isResourceWrapper(to)) {
                                    // Replace top of stack if DUP'd receiver is still on stack
                                    retagStackAndLocalsResource(stack, locals, receiver, wrappedRes);
                                } else {
                                    // Passed to non-wrapper object (e.g. InputStreamResource, Attachment, etc.) -> ownership escaped
                                    resources.get(wrappedRes).handled = true;
                                }
                            } else if (TRACKED_RESOURCE_CLASSES.contains(to) && receiver.resourceId < 0) {
                                int id = resources.size();
                                resources.add(new TrackedResource(id, to, curLine));
                                retagStackAndLocalsResource(stack, locals, receiver, id);
                            }
                        } else if (!tn.equals("close")) {
                            // If passed as an argument (not receiver) to a helper/ownership-taking method, mark handled unless known non-closing utility
                            for (Val arg : args) {
                                if (arg.resourceId >= 0 && !isNonClosingArgConsumer(to, tn)) {
                                    resources.get(arg.resourceId).handled = true;
                                }
                            }
                        }
                    }

                    // Rule 13: also tag new kotlin/Pair(k, v) with pairKey
                    if (checkDupColl && tn.equals("<init>") && to.equals("kotlin/Pair")
                            && args.length == 2 && receiver != null && args[0].constKey != null) {
                        retagStackAndLocalsPairKey(stack, locals, receiver, args[0].constKey);
                    }

                    // Rule 13: duplicate-collection-arg
                    if (checkDupColl) {
                        checkCollectionFactoryDuplicates(
                                to, tn, td, args, arrays,
                                moduleId, owner, sourceFile, methodName, curLine, findings
                        );
                    }

                    // Compute return value
                    String retDesc = mtd.returnType().descriptorString();
                    if (!retDesc.equals("V")) {
                        Val retVal = computeInvokeReturnVal(
                                to, tn, td, retDesc, receiver, args,
                                checkUnclosed, resources, curLine
                        );
                        stack.push(retVal);
                    }
                }
                continue;
            }

            if (!needSim) continue;

            // Remaining stack-sim instructions
            if (el instanceof ConstantInstruction ci) {
                Opcode op = ci.opcode();
                if (op == Opcode.ACONST_NULL) {
                    stack.push(Val.NULL);
                } else {
                    ConstantDesc cv = ci.constantValue();
                    if (cv instanceof String s) {
                        stack.push(Val.ofConst("java/lang/String", false, "S:" + s));
                    } else if (cv instanceof Integer iv) {
                        stack.push(Val.ofConst("I", false, "I:" + iv));
                    } else if (cv instanceof Long lv) {
                        stack.push(Val.ofConst("J", true, "L:" + lv));
                    } else if (cv instanceof Float fv) {
                        stack.push(Val.ofConst("F", false, "F:" + fv));
                    } else if (cv instanceof Double dv) {
                        stack.push(Val.ofConst("D", true, "D:" + dv));
                    } else if (cv instanceof ClassDesc cd) {
                        stack.push(Val.ofConst("java/lang/Class", false, "C:" + cd.descriptorString()));
                    } else {
                        stack.push(Val.UNKNOWN);
                    }
                }
            } else if (el instanceof LoadInstruction li) {
                Val v = locals.getOrDefault(li.slot(), Val.ofType(typeKindToDesc(li.typeKind())));
                stack.push(v);
            } else if (el instanceof StoreInstruction si) {
                Val v = pop1(stack);
                locals.put(si.slot(), v);
                if (checkUnusedVar && !isSuspendMethod && !isKotlinDefaultOrAccessor
                        && si.slot() >= paramEndSlot && v.callOrigin != null) {
                    callStores.add(new StoreRecord(i, si.slot(), v.callOrigin, curLine));
                }
            } else if (el instanceof NewObjectInstruction noi) {
                String cn = noi.className().asInternalName();
                stack.push(new Val(cn, false, null, null, -1, -1, null));
            } else if (el instanceof NewReferenceArrayInstruction nra) {
                int aid = arrays.size();
                arrays.add(new TrackedArray(aid));
                pop1(stack); // length
                stack.push(Val.ofArray("[" + nra.componentType().asInternalName(), aid));
            } else if (el instanceof NewPrimitiveArrayInstruction) {
                pop1(stack); // length
                stack.push(Val.ofType("[P"));
            } else if (el instanceof NewMultiArrayInstruction nma) {
                for (int d = 0; d < nma.dimensions(); d++) pop1(stack);
                stack.push(Val.ofType(nma.arrayType().asInternalName()));
            } else if (el instanceof ArrayStoreInstruction) {
                Val val = pop1(stack);
                Val idxVal = pop1(stack);
                Val arrVal = pop1(stack);
                if (checkUnclosed && val.resourceId >= 0) {
                    resources.get(val.resourceId).handled = true;
                }
                if (checkDupColl && arrVal.arrayId >= 0 && idxVal.constKey != null && idxVal.constKey.startsWith("I:")) {
                    TrackedArray ta = arrays.get(arrVal.arrayId);
                    if (!ta.tainted) {
                        int idx = Integer.parseInt(idxVal.constKey.substring(2));
                        String key = val.pairKey != null ? val.pairKey : val.constKey;
                        if (key != null) {
                            ta.elemConst.put(idx, key);
                            ta.elemLine.put(idx, curLine);
                        }
                    }
                }
            } else if (el instanceof ArrayLoadInstruction ali) {
                pop1(stack); // index
                pop1(stack); // array
                stack.push(Val.ofType(typeKindToDesc(ali.typeKind())));
            } else if (el instanceof FieldInstruction fi) {
                Opcode op = fi.opcode();
                String ftype = fi.type().stringValue();
                String finternal = descToInternal(ftype);
                if (op == Opcode.GETSTATIC) {
                    String ck = "F:" + fi.owner().asInternalName() + "." + fi.name().stringValue();
                    boolean wide = ftype.equals("J") || ftype.equals("D");
                    stack.push(Val.ofConst(finternal != null ? finternal : ftype, wide, ck));
                } else if (op == Opcode.GETFIELD) {
                    pop1(stack);
                    stack.push(Val.ofType(finternal != null ? finternal : ftype));
                } else if (op == Opcode.PUTSTATIC) {
                    Val v = pop1(stack);
                    if (checkUnclosed && v.resourceId >= 0) resources.get(v.resourceId).handled = true;
                } else if (op == Opcode.PUTFIELD) {
                    Val v = pop1(stack);
                    pop1(stack);
                    if (checkUnclosed && v.resourceId >= 0) resources.get(v.resourceId).handled = true;
                }
            } else if (el instanceof StackInstruction si) {
                simulateStackOp(stack, si.opcode());
            } else if (el instanceof TypeCheckInstruction tci) {
                Val top = pop1(stack);
                if (tci.opcode() == Opcode.CHECKCAST) {
                    stack.push(new Val(tci.type().asInternalName(), false, top.constKey, top.pairKey, top.resourceId, top.arrayId, top.callOrigin));
                } else {
                    stack.push(Val.PRIM); // INSTANCEOF
                }
            } else if (el instanceof ConvertInstruction conv) {
                pop1(stack);
                stack.push(Val.ofType(typeKindToDesc(conv.toType())));
            } else if (el instanceof OperatorInstruction oi) {
                simulateOperator(stack, oi);
            } else if (el instanceof InvokeDynamicInstruction indy) {
                MethodTypeDesc mtd = indy.typeSymbol();
                for (int a = 0; a < mtd.parameterCount(); a++) {
                    Val v = pop1(stack);
                    if (checkUnclosed && v.resourceId >= 0) resources.get(v.resourceId).handled = true;
                }
                String ret = mtd.returnType().descriptorString();
                if (!ret.equals("V")) {
                    String in = descToInternal(ret);
                    stack.push(Val.ofType(in != null ? in : ret));
                }
            } else if (el instanceof BranchInstruction bi) {
                Opcode op = bi.opcode();
                // Rule 8: boxed-reference-equality
                if (op == Opcode.IF_ACMPEQ || op == Opcode.IF_ACMPNE) {
                    Val v2 = pop1(stack);
                    Val v1 = pop1(stack);
                    if (checkBoxedEq && BOXED_NUMERIC_TYPES.contains(v1.type) && BOXED_NUMERIC_TYPES.contains(v2.type)) {
                        String t1 = v1.type.substring(v1.type.lastIndexOf('/') + 1);
                        String t2 = v2.type.substring(v2.type.lastIndexOf('/') + 1);
                        findings.add(new Finding(
                                R_BOXED_EQ, "warning", moduleId, owner, sourceFile, curLine,
                                owner.replace('/', '.') + "." + methodName,
                                "Reference equality comparison (===/==) on boxed numeric types " + t1 + " and " + t2 + "; compare values with equals() or =="
                        ));
                    }
                    saveFrame(savedFrames, bi.target(), stack, locals);
                } else if (op == Opcode.GOTO || op == Opcode.GOTO_W) {
                    saveFrame(savedFrames, bi.target(), stack, locals);
                    fallthroughDead = true;
                } else {
                    int pops = branchPopCount(op);
                    for (int p = 0; p < pops; p++) pop1(stack);
                    saveFrame(savedFrames, bi.target(), stack, locals);
                }
            } else if (el instanceof LookupSwitchInstruction lsi) {
                pop1(stack);
                saveFrame(savedFrames, lsi.defaultTarget(), stack, locals);
                for (var c : lsi.cases()) saveFrame(savedFrames, c.target(), stack, locals);
                fallthroughDead = true;
            } else if (el instanceof TableSwitchInstruction tsi) {
                pop1(stack);
                saveFrame(savedFrames, tsi.defaultTarget(), stack, locals);
                for (var c : tsi.cases()) saveFrame(savedFrames, c.target(), stack, locals);
                fallthroughDead = true;
            } else if (el instanceof ReturnInstruction ri) {
                if (ri.opcode() != Opcode.RETURN) {
                    Val rv = pop1(stack);
                    if (checkUnclosed && rv.resourceId >= 0) {
                        resources.get(rv.resourceId).handled = true;
                    }
                }
                fallthroughDead = true;
            } else if (el instanceof ThrowInstruction) {
                pop1(stack);
                fallthroughDead = true;
            }
        }

        // Rule 11: report unclosed resources
        if (checkUnclosed && !methodCallsCloseFinally && !resources.isEmpty()) {
            for (TrackedResource tr : resources) {
                if (!tr.handled) {
                    String simple = tr.typeName.substring(tr.typeName.lastIndexOf('/') + 1);
                    findings.add(new Finding(
                            R_UNCLOSED_RES, "warning", moduleId, owner, sourceFile, tr.line,
                            owner.replace('/', '.') + "." + methodName,
                            "Locally created " + simple + " is never closed (use Kotlin .use { } or try-with-resources)"
                    ));
                }
            }
        }

        // Rule 12: unused-call-variable (CFG reachability verification!)
        if (checkUnusedVar && !callStores.isEmpty() && !localVars.isEmpty()) {
            checkUnusedCallVariables(
                    moduleId, owner, sourceFile, methodName,
                    code, elements, labelToIdx, localVars, callStores, findings
            );
        }
    }

    private static Val computeInvokeReturnVal(
            String to, String tn, String td, String retDesc,
            Val receiver, Val[] args,
            boolean checkUnclosed, List<TrackedResource> resources, int curLine
    ) {
        String retInternal = descToInternal(retDesc);
        // Boxed constant valueOf (e.g. Integer.valueOf(1) -> preserves constKey for setOf/mapOf!)
        if (tn.equals("valueOf") && args.length == 1 && args[0].constKey != null && BOXED_NUMERIC_TYPES.contains(to)) {
            return Val.ofConst(to, false, args[0].constKey);
        }
        // Kotlin Pair: TuplesKt.to(k, v) or Map.entry(k, v)
        if (((to.equals("kotlin/TuplesKt") && tn.equals("to")) || (to.equals("java/util/Map") && tn.equals("entry")))
                && args.length == 2) {
            Val v = Val.ofType(retInternal != null ? retInternal : retDesc);
            if (args[0].constKey != null) return v.withPairKey(args[0].constKey);
            return v;
        }
        // Tracked factory methods returning closeable resources
        if (checkUnclosed && isResourceFactoryMethod(to, tn, td)) {
            int id = resources.size();
            String resType = retInternal != null ? retInternal : to;
            resources.add(new TrackedResource(id, resType, curLine));
            return Val.ofResource(resType, id);
        }
        // Non-trivial method call origin (for Rule 12: unused-call-variable)
        String callOrigin = null;
        if (isNonTrivialCallForUnusedVar(to, tn)) {
            callOrigin = to.substring(to.lastIndexOf('/') + 1) + "." + tn + "()";
        }
        Val v = Val.ofType(retInternal != null ? retInternal : retDesc);
        return callOrigin != null ? v.withCallOrigin(callOrigin) : v;
    }

    private static boolean isResourceFactoryMethod(String owner, String name, String desc) {
        if (owner.equals("java/nio/file/Files")) {
            return name.equals("newInputStream") || name.equals("newOutputStream")
                    || name.equals("newBufferedReader") || name.equals("newBufferedWriter")
                    || name.equals("newByteChannel");
        }
        if ((owner.equals("javax/sql/DataSource") || owner.equals("java/sql/DriverManager")) && name.equals("getConnection")) {
            return true;
        }
        if (owner.equals("java/sql/Connection") && (name.equals("prepareStatement") || name.equals("createStatement") || name.equals("prepareCall"))) {
            return true;
        }
        if ((owner.equals("java/sql/PreparedStatement") || owner.equals("java/sql/Statement") || owner.equals("java/sql/CallableStatement"))
                && name.equals("executeQuery")) {
            return true;
        }
        if ((owner.equals("java/lang/Class") || owner.equals("java/lang/ClassLoader")) && name.equals("getResourceAsStream")) {
            return true;
        }
        return owner.equals("java/net/URL") && name.equals("openStream");
    }

    private static boolean isResourceWrapper(String owner) {
        for (String p : RESOURCE_WRAPPER_PREFIXES) {
            if (owner.startsWith(p)) return true;
        }
        return false;
    }

    private static boolean isNonClosingArgConsumer(String owner, String name) {
        // Calling e.g. Objects.requireNonNull(res), Intrinsics.checkNotNull*(res), InputStream.transferTo(out) does NOT close res
        if (owner.equals("kotlin/jvm/internal/Intrinsics") || owner.equals("java/util/Objects")) return true;
        return owner.startsWith("java/io/") && (name.equals("transferTo") || name.equals("read") || name.equals("write"));
    }

    private static void retagStackAndLocalsResource(Deque<Val> stack, Map<Integer, Val> locals, Val oldRef, int resId) {
        Val updated = new Val(oldRef.type, oldRef.wide, oldRef.constKey, oldRef.pairKey, resId, oldRef.arrayId, oldRef.callOrigin);
        List<Val> items = new ArrayList<>(stack);
        stack.clear();
        for (int i = items.size() - 1; i >= 0; i--) {
            Val v = items.get(i);
            stack.push(v == oldRef ? updated : v);
        }
        for (var e : locals.entrySet()) {
            if (e.getValue() == oldRef) e.setValue(updated);
        }
    }

    private static boolean isPureImmutableCall(String owner, String name, String desc) {
        if (desc.endsWith(")V")) return false;
        if (owner.equals("java/math/BigDecimal")) return PURE_BIGDECIMAL_METHODS.contains(name);
        if (owner.equals("java/math/BigInteger")) return PURE_BIGINTEGER_METHODS.contains(name);
        if (owner.equals("java/lang/String")) return PURE_STRING_METHODS.contains(name);
        if (JAVA_TIME_IMMUTABLE_TYPES.contains(owner)) {
            return name.startsWith("plus") || name.startsWith("minus") || name.startsWith("with")
                    || name.equals("truncatedTo") || name.equals("negated") || name.equals("abs")
                    || name.equals("multipliedBy") || name.equals("dividedBy") || name.equals("normalized")
                    || name.startsWith("atStartOfDay") || name.startsWith("atZone") || name.startsWith("atOffset");
        }
        return false;
    }

    private static boolean isReturnValuePopped(List<CodeElement> elements, int invokeIdx) {
        int j = invokeIdx + 1;
        while (j < elements.size()) {
            CodeElement next = elements.get(j);
            if (next instanceof LineNumber || next instanceof LocalVariable || next instanceof LocalVariableType) {
                j++;
                continue;
            }
            if (next instanceof StackInstruction si && (si.opcode() == Opcode.POP || si.opcode() == Opcode.POP2)) {
                return true;
            }
            // Handle Kotlin platform-type checkNotNullExpressionValue before POP: DUP, LDC, INVOKESTATIC Intrinsics.checkNotNull*, POP
            if (next instanceof StackInstruction si && si.opcode() == Opcode.DUP) {
                int k = j + 1;
                while (k < Math.min(elements.size(), j + 5)) {
                    CodeElement e2 = elements.get(k);
                    if (e2 instanceof LineNumber || e2 instanceof LocalVariable || e2 instanceof ConstantInstruction) {
                        k++;
                        continue;
                    }
                    if (e2 instanceof InvokeInstruction inv2
                            && inv2.owner().asInternalName().equals("kotlin/jvm/internal/Intrinsics")
                            && inv2.name().stringValue().startsWith("checkNotNull")) {
                        return isReturnValuePopped(elements, k);
                    }
                    return false;
                }
            }
            return false;
        }
        return false;
    }

    private static boolean isBlockingSynchronizedCall(String owner, String name) {
        if (owner.equals("java/lang/Thread") && name.equals("sleep")) return true;
        if (owner.startsWith("java/sql/") || (owner.equals("javax/sql/DataSource") && name.equals("getConnection"))) return true;
        if (owner.equals("no/beint/vev/Db") && !name.equals("inWriteTransaction") && !name.equals("currentTenantId")) return true;
        if (owner.equals("java/net/http/HttpClient") && name.equals("send")) return true;
        if (owner.equals("java/net/URL") && (name.equals("openConnection") || name.equals("openStream"))) return true;
        if ((owner.equals("java/net/HttpURLConnection") || owner.equals("javax/net/ssl/HttpsURLConnection"))
                && (name.equals("connect") || name.equals("getResponseCode") || name.equals("getInputStream") || name.equals("getOutputStream"))) return true;
        if ((owner.equals("java/net/Socket") || owner.equals("javax/net/ssl/SSLSocket"))
                && (name.equals("connect") || name.equals("startHandshake") || name.equals("<init>"))) return true;
        if (owner.equals("org/springframework/web/client/RestClient$ResponseSpec")
                && (name.equals("body") || name.equals("toEntity") || name.equals("toBodilessEntity"))) return true;
        if (owner.startsWith("org/springframework/web/client/RestClient$") && name.equals("exchange")) return true;
        if (owner.equals("org/springframework/web/client/RestTemplate")
                && (name.equals("exchange") || name.equals("execute") || name.startsWith("getFor") || name.startsWith("postFor") || name.equals("put") || name.equals("delete"))) return true;
        if (owner.equals("okhttp3/Call") && name.equals("execute")) return true;
        if ((owner.equals("org/apache/hc/client5/http/classic/HttpClient") || owner.equals("org/apache/http/client/HttpClient")) && name.equals("execute")) return true;
        if (owner.equals("jakarta/mail/Transport") && (name.equals("send") || name.equals("sendMessage"))) return true;
        if (owner.equals("java/lang/Process") && name.equals("waitFor")) return true;
        if (owner.equals("java/lang/ProcessBuilder") && name.equals("start")) return true;
        return false;
    }

    private static boolean isFollowedByAthrow(List<CodeElement> elements, int idx) {
        for (int j = idx + 1; j < Math.min(elements.size(), idx + 5); j++) {
            CodeElement el = elements.get(j);
            if (el instanceof ThrowInstruction) return true;
            if (el instanceof ReturnInstruction || el instanceof BranchInstruction || el instanceof InvokeInstruction) return false;
        }
        return false;
    }

    // ===== Rule 9: Swallowed InterruptedException =====
    private static void checkSwallowedInterruptedException(
            String moduleId, String owner, String sourceFile, String methodName, int methodFirstLine,
            CodeModel code, List<CodeElement> elements, Map<Label, Integer> labelToIdx, List<Finding> findings
    ) {
        Set<Integer> checkedHandlers = new HashSet<>();
        for (var ex : code.exceptionHandlers()) {
            if (ex.catchType().isEmpty()) continue;
            if (!ex.catchType().get().asInternalName().equals("java/lang/InterruptedException")) continue;

            Integer startIdx = labelToIdx.get(ex.handler());
            if (startIdx == null || !checkedHandlers.add(startIdx)) continue;

            // Find post-try merge target (usually GOTO right before tryEnd or at tryEnd)
            Set<Integer> stopIndices = new HashSet<>();
            Integer tryEndIdx = labelToIdx.get(ex.tryEnd());
            if (tryEndIdx != null) {
                for (int k = Math.max(0, tryEndIdx - 3); k <= Math.min(elements.size() - 1, tryEndIdx + 2); k++) {
                    if (elements.get(k) instanceof BranchInstruction bi && (bi.opcode() == Opcode.GOTO || bi.opcode() == Opcode.GOTO_W)) {
                        Integer t = labelToIdx.get(bi.target());
                        if (t != null && t > startIdx) stopIndices.add(t);
                    }
                }
            }

            // BFS over catch handler block without crossing merge target
            boolean restoresOrRethrows = false;
            int handlerLine = 0;
            Deque<Integer> q = new ArrayDeque<>();
            Set<Integer> visited = new HashSet<>();
            q.add(startIdx);
            visited.add(startIdx);
            int steps = 0;

            while (!q.isEmpty() && steps++ < 400) {
                int idx = q.poll();
                if (idx < 0 || idx >= elements.size() || stopIndices.contains(idx)) continue;
                CodeElement el = elements.get(idx);
                if (el instanceof LineNumber ln && handlerLine == 0) {
                    handlerLine = ln.line();
                }
                if (el instanceof ThrowInstruction) {
                    restoresOrRethrows = true;
                    break;
                }
                if (el instanceof InvokeInstruction inv) {
                    if (inv.owner().asInternalName().equals("java/lang/Thread") && inv.name().stringValue().equals("interrupt")) {
                        restoresOrRethrows = true;
                        break;
                    }
                }
                if (el instanceof ReturnInstruction) continue;
                if (el instanceof BranchInstruction bi) {
                    Integer t = labelToIdx.get(bi.target());
                    if (t != null && !stopIndices.contains(t) && visited.add(t)) q.add(t);
                    if (bi.opcode() != Opcode.GOTO && bi.opcode() != Opcode.GOTO_W) {
                        if (visited.add(idx + 1)) q.add(idx + 1);
                    }
                    continue;
                }
                if (el instanceof LookupSwitchInstruction lsi) {
                    Integer d = labelToIdx.get(lsi.defaultTarget());
                    if (d != null && !stopIndices.contains(d) && visited.add(d)) q.add(d);
                    for (var c : lsi.cases()) {
                        Integer t = labelToIdx.get(c.target());
                        if (t != null && !stopIndices.contains(t) && visited.add(t)) q.add(t);
                    }
                    continue;
                }
                if (el instanceof TableSwitchInstruction tsi) {
                    Integer d = labelToIdx.get(tsi.defaultTarget());
                    if (d != null && !stopIndices.contains(d) && visited.add(d)) q.add(d);
                    for (var c : tsi.cases()) {
                        Integer t = labelToIdx.get(c.target());
                        if (t != null && !stopIndices.contains(t) && visited.add(t)) q.add(t);
                    }
                    continue;
                }
                if (visited.add(idx + 1)) q.add(idx + 1);
            }

            if (!restoresOrRethrows) {
                findings.add(new Finding(
                        R_SWALLOWED_INT, "warning", moduleId, owner, sourceFile,
                        handlerLine > 0 ? handlerLine : methodFirstLine,
                        owner.replace('/', '.') + "." + methodName,
                        "Catch block for InterruptedException neither rethrows nor calls Thread.currentThread().interrupt()"
                ));
            }
        }
    }

    // ===== Rule 12: Unused Call Variable (CFG liveness check) =====
    private static boolean isNonTrivialCallForUnusedVar(String owner, String name) {
        if (name.startsWith("<") || name.contains("$")) return false;
        if (COMPONENT_METHOD_PAT.matcher(name).matches()) return false;
        if (TRIVIAL_UNUSED_VAR_METHODS.contains(name)) return false;
        if (owner.startsWith("kotlin/") || owner.startsWith("java/lang/") || owner.startsWith("java/util/")
                || owner.startsWith("java/time/") || owner.startsWith("java/math/") || owner.startsWith("java/nio/")
                || owner.startsWith("java/io/") || owner.startsWith("org/slf4j/")) {
            return false;
        }
        return true;
    }

    private static void checkUnusedCallVariables(
            String moduleId, String owner, String sourceFile, String methodName,
            CodeModel code, List<CodeElement> elements, Map<Label, Integer> labelToIdx,
            List<LocalVariable> localVars, List<StoreRecord> callStores, List<Finding> findings
    ) {
        // Precompute exception handler ranges
        record ExRange(int start, int end, int handler) {}
        List<ExRange> exRanges = new ArrayList<>();
        for (var ex : code.exceptionHandlers()) {
            Integer s = labelToIdx.get(ex.tryStart());
            Integer e = labelToIdx.get(ex.tryEnd());
            Integer h = labelToIdx.get(ex.handler());
            if (s != null && e != null && h != null) exRanges.add(new ExRange(s, e, h));
        }

        // Identify inlined lambda scopes ($i$a$...) to avoid flagging unused inlined lambda params
        List<int[]> inlineScopes = new ArrayList<>();
        for (LocalVariable lv : localVars) {
            if (lv.name().stringValue().startsWith("$i$a$") || lv.name().stringValue().startsWith("$i$f$")) {
                Integer s = labelToIdx.get(lv.startScope());
                Integer e = labelToIdx.get(lv.endScope());
                if (s != null && e != null) inlineScopes.add(new int[]{s, e});
            }
        }

        for (StoreRecord sr : callStores) {
            // Find exact LocalVariable name covering sr.elemIdx + 1
            String varName = findLocalVarName(localVars, labelToIdx, sr.slot(), sr.elemIdx());
            if (varName == null) continue;
            if (varName.equals("_") || varName.equals("this") || varName.equals("it")
                    || varName.startsWith("$") || varName.startsWith("var")) {
                continue;
            }
            // Skip if stored inside an inlined lambda where Kotlin may generate synthetic bindings
            boolean inInline = false;
            for (int[] sc : inlineScopes) {
                if (sr.elemIdx() >= sc[0] && sr.elemIdx() <= sc[1]) {
                    inInline = true;
                    break;
                }
            }
            if (inInline) continue;

            // CFG forward search from sr.elemIdx + 1: is sr.slot ever read before overwrite?
            boolean isRead = false;
            Deque<Integer> q = new ArrayDeque<>();
            BitSet visited = new BitSet(elements.size());
            if (sr.elemIdx() + 1 < elements.size()) {
                q.add(sr.elemIdx() + 1);
                visited.set(sr.elemIdx() + 1);
            }
            while (!q.isEmpty()) {
                int idx = q.poll();
                if (idx < 0 || idx >= elements.size()) continue;
                // Follow any exception handler covering this PC
                for (ExRange er : exRanges) {
                    if (idx >= er.start() && idx < er.end() && !visited.get(er.handler())) {
                        visited.set(er.handler());
                        q.add(er.handler());
                    }
                }
                CodeElement el = elements.get(idx);
                if (el instanceof LoadInstruction li && li.slot() == sr.slot()) {
                    isRead = true;
                    break;
                }
                if (el instanceof IncrementInstruction ii && ii.slot() == sr.slot()) {
                    isRead = true;
                    break;
                }
                if (el instanceof StoreInstruction si && si.slot() == sr.slot()) {
                    continue; // overwritten along this path without being read
                }
                if (el instanceof ReturnInstruction || el instanceof ThrowInstruction) {
                    continue;
                }
                if (el instanceof BranchInstruction bi) {
                    Integer t = labelToIdx.get(bi.target());
                    if (t != null && !visited.get(t)) { visited.set(t); q.add(t); }
                    if (bi.opcode() != Opcode.GOTO && bi.opcode() != Opcode.GOTO_W) {
                        if (idx + 1 < elements.size() && !visited.get(idx + 1)) { visited.set(idx + 1); q.add(idx + 1); }
                    }
                    continue;
                }
                if (el instanceof LookupSwitchInstruction lsi) {
                    Integer d = labelToIdx.get(lsi.defaultTarget());
                    if (d != null && !visited.get(d)) { visited.set(d); q.add(d); }
                    for (var c : lsi.cases()) {
                        Integer t = labelToIdx.get(c.target());
                        if (t != null && !visited.get(t)) { visited.set(t); q.add(t); }
                    }
                    continue;
                }
                if (el instanceof TableSwitchInstruction tsi) {
                    Integer d = labelToIdx.get(tsi.defaultTarget());
                    if (d != null && !visited.get(d)) { visited.set(d); q.add(d); }
                    for (var c : tsi.cases()) {
                        Integer t = labelToIdx.get(c.target());
                        if (t != null && !visited.get(t)) { visited.set(t); q.add(t); }
                    }
                    continue;
                }
                if (idx + 1 < elements.size() && !visited.get(idx + 1)) {
                    visited.set(idx + 1);
                    q.add(idx + 1);
                }
            }

            if (!isRead) {
                findings.add(new Finding(
                        R_UNUSED_CALL_VAR, "warning", moduleId, owner, sourceFile, sr.line(),
                        owner.replace('/', '.') + "." + methodName + "#" + varName,
                        "Local variable '" + varName + "' initialized from " + sr.callOrigin() + " is never read"
                ));
            }
        }
    }

    private static String findLocalVarName(List<LocalVariable> localVars, Map<Label, Integer> labelToIdx, int slot, int storeIdx) {
        String best = null;
        int bestDist = Integer.MAX_VALUE;
        for (LocalVariable lv : localVars) {
            if (lv.slot() != slot) continue;
            Integer s = labelToIdx.get(lv.startScope());
            Integer e = labelToIdx.get(lv.endScope());
            if (s == null || e == null) continue;
            // Local variable scope typically starts right after ASTORE/ISTORE (within a few elements)
            if (s >= storeIdx && s <= storeIdx + 4 && e >= s) {
                int d = s - storeIdx;
                if (d < bestDist) {
                    bestDist = d;
                    best = lv.name().stringValue();
                }
            }
        }
        return best;
    }

    // ===== Rule 13: Duplicate Collection Arguments =====
    private static void checkCollectionFactoryDuplicates(
            String to, String tn, String td, Val[] args, List<TrackedArray> arrays,
            String moduleId, String owner, String sourceFile, String methodName, int curLine, List<Finding> findings
    ) {
        // Kotlin SetsKt.*Of([Ljava/lang/Object;) and MapsKt.*Of([Lkotlin/Pair;)
        if ((to.equals("kotlin/collections/SetsKt") && KOTLIN_SET_FACTORIES.contains(tn) && args.length == 1 && args[0].arrayId >= 0)
                || (to.equals("kotlin/collections/MapsKt") && KOTLIN_MAP_FACTORIES.contains(tn) && args.length == 1 && args[0].arrayId >= 0)
                || (to.equals("java/util/Set") && tn.equals("of") && args.length == 1 && args[0].arrayId >= 0)
                || (to.equals("java/util/Map") && tn.equals("ofEntries") && args.length == 1 && args[0].arrayId >= 0)) {
            boolean isMap = to.contains("Map");
            TrackedArray ta = arrays.get(args[0].arrayId);
            if (ta.tainted) return;
            reportDuplicateKeys(ta.elemConst, ta.elemLine, isMap, tn, moduleId, owner, sourceFile, methodName, curLine, findings);
            return;
        }
        // Java Set.of(e1, e2, ...)
        if (to.equals("java/util/Set") && tn.equals("of") && args.length >= 2) {
            Map<Integer, String> elems = new LinkedHashMap<>();
            Map<Integer, Integer> lines = new HashMap<>();
            for (int k = 0; k < args.length; k++) {
                if (args[k].constKey != null) {
                    elems.put(k, args[k].constKey);
                    lines.put(k, curLine);
                }
            }
            reportDuplicateKeys(elems, lines, false, "Set.of", moduleId, owner, sourceFile, methodName, curLine, findings);
            return;
        }
        // Java Map.of(k1, v1, k2, v2, ...)
        if (to.equals("java/util/Map") && tn.equals("of") && args.length >= 4 && args.length % 2 == 0) {
            Map<Integer, String> elems = new LinkedHashMap<>();
            Map<Integer, Integer> lines = new HashMap<>();
            for (int k = 0; k < args.length; k += 2) {
                if (args[k].constKey != null) {
                    elems.put(k / 2, args[k].constKey);
                    lines.put(k / 2, curLine);
                }
            }
            reportDuplicateKeys(elems, lines, true, "Map.of", moduleId, owner, sourceFile, methodName, curLine, findings);
        }
    }

    private static void reportDuplicateKeys(
            Map<Integer, String> elems, Map<Integer, Integer> elemLines, boolean isMap, String fnName,
            String moduleId, String owner, String sourceFile, String methodName, int callLine, List<Finding> findings
    ) {
        Map<String, Integer> seen = new HashMap<>();
        Set<String> reported = new HashSet<>();
        for (var e : elems.entrySet()) {
            String key = e.getValue();
            if (seen.containsKey(key) && reported.add(key)) {
                int line = elemLines.getOrDefault(e.getKey(), callLine);
                findings.add(new Finding(
                        R_DUP_COLL_ARG, "warning", moduleId, owner, sourceFile, line,
                        owner.replace('/', '.') + "." + methodName,
                        "Duplicate " + (isMap ? "key" : "value") + " " + formatConstKey(key) + " in " + fnName + "(...)"
                ));
            } else {
                seen.put(key, e.getKey());
            }
        }
    }

    private static String formatConstKey(String ck) {
        if (ck.startsWith("S:")) return "\"" + ck.substring(2) + "\"";
        if (ck.startsWith("F:")) {
            String f = ck.substring(2);
            int slash = f.lastIndexOf('/');
            return slash >= 0 ? f.substring(slash + 1) : f;
        }
        if (ck.length() > 2 && ck.charAt(1) == ':') return ck.substring(2);
        return ck;
    }

    // ===== Pass 2 Rule 1: security-self-invocation =====
    private static void runSecuritySelfInvocation(
            Map<String, ClassInfo> classes, Set<String> scopeModules, List<Finding> findings
    ) {
        // 1. Resolve transitive meta-annotations carrying @PreAuthorize (e.g. no.reai.sec.*, no.utin.*)
        Map<String, List<String>> annToExprs = new HashMap<>();
        Map<String, Set<String>> annMeta = new HashMap<>();
        for (ClassInfo ci : classes.values()) {
            if (!ci.isAnnotation) continue;
            String desc = "L" + ci.internalName + ";";
            if (!ci.classDirectPreAuthorizeExprs.isEmpty()) {
                annToExprs.put(desc, ci.classDirectPreAuthorizeExprs);
            }
            annMeta.put(desc, ci.classAnnotations);
        }

        // Fixed-point transitive resolution of composed @PreAuthorize meta-annotations
        boolean changed = true;
        int iter = 0;
        while (changed && iter++ < 10) {
            changed = false;
            for (var e : annMeta.entrySet()) {
                List<String> collected = annToExprs.get(e.getKey());
                for (String meta : e.getValue()) {
                    List<String> metaExprs = annToExprs.get(meta);
                    if (metaExprs != null && !metaExprs.isEmpty()) {
                        if (collected == null) {
                            collected = new ArrayList<>();
                            annToExprs.put(e.getKey(), collected);
                        }
                        for (String expr : metaExprs) {
                            if (!collected.contains(expr)) {
                                collected.add(expr);
                                changed = true;
                            }
                        }
                    }
                }
            }
        }

        // Detect whether AuthorityHierarchy exists in the workspace (ReAI)
        boolean hasAuthorityHierarchy = classes.containsKey("no/reai/sec/AuthorityHierarchy");
        Map<String, Set<String>> authorityImplies = hasAuthorityHierarchy ? buildReaiAuthorityHierarchy(classes) : Map.of();

        // Also resolve Spring stereotype meta-annotations
        Set<String> springStereotypes = resolveMetaAnnotations(classes, SPRING_STEREOTYPE_ANNS);

        // Map inner/lambda/anonymous classes (Foo$bar$1) to their enclosing class & methods
        Map<String, List<ClassInfo>> innerClassesByOuter = new HashMap<>();
        for (ClassInfo ci : classes.values()) {
            int dollar = ci.internalName.indexOf('$');
            if (dollar > 0) {
                String outer = ci.internalName.substring(0, dollar);
                innerClassesByOuter.computeIfAbsent(outer, k -> new ArrayList<>()).add(ci);
            }
        }

        // Inspect each class
        for (ClassInfo ci : classes.values()) {
            if (ci.isGenerated || ci.isInterface || ci.isAnnotation || ci.isEnum) continue;
            if (!scopeModules.isEmpty() && !scopeModules.contains(ci.moduleId)) continue;
            if (ci.internalName.contains("$")) continue;

            // Compute class-level guard
            List<String> classExprs = resolveGuardExprs(ci.classAnnotations, ci.classDirectPreAuthorizeExprs, annToExprs);
            GuardFormula classGuard = GuardFormula.fromAll(classExprs);

            // Check if class has any method-level or class-level security guard
            Map<MethodSig, GuardFormula> methodEffectiveGuard = new HashMap<>();
            Map<MethodSig, GuardFormula> methodExplicitGuard = new HashMap<>();
            boolean anyGuardedMethod = false;

            for (var entry : ci.methods.entrySet()) {
                MethodSig sig = entry.getKey();
                MethodInfo mi = entry.getValue();
                if (mi.name.startsWith("<")) continue;
                boolean isSynth = (mi.flags & (ClassFile.ACC_SYNTHETIC | ClassFile.ACC_BRIDGE)) != 0;
                boolean isStatic = (mi.flags & ClassFile.ACC_STATIC) != 0;
                boolean isPrivate = (mi.flags & ClassFile.ACC_PRIVATE) != 0;

                List<String> mExprs = resolveGuardExprs(mi.annotations, mi.directPreAuthorizeExprs, annToExprs);
                if (!mExprs.isEmpty()) {
                    GuardFormula g = GuardFormula.fromAll(mExprs);
                    if (!g.isPermitAll()) {
                        methodExplicitGuard.put(sig, g);
                        methodEffectiveGuard.put(sig, g);
                        anyGuardedMethod = true;
                    }
                } else if (!classGuard.isEmpty() && !classGuard.isPermitAll()
                        && !isSynth && !isStatic && !isPrivate && !mi.isTrivialAccessor
                        && !STANDARD_OBJECT_METHODS.contains(mi.name)
                        && !KOTLIN_SYNTHETIC_METHOD_NAMES.contains(mi.name)
                        && !COMPONENT_METHOD_PAT.matcher(mi.name).matches()) {
                    methodEffectiveGuard.put(sig, classGuard);
                    anyGuardedMethod = true;
                }
            }

            if (!anyGuardedMethod) continue;

            // Verify this is a Spring-managed bean (or has explicit security annotations)
            boolean isSpringBean = hasAny(ci.classAnnotations, springStereotypes)
                    || !classGuard.isEmpty() || !methodExplicitGuard.isEmpty();
            if (!isSpringBean) continue;

            // Build intra-class call graph (including $default bridges, lambdas, private helpers, and inner lambda classes)
            Map<MethodSig, Set<MethodSig>> intraEdges = new HashMap<>();
            for (var entry : ci.methods.entrySet()) {
                MethodSig callerSig = entry.getKey();
                MethodInfo caller = entry.getValue();
                for (MemberRef call : caller.sameClassCalls) {
                    if (call.name().startsWith("<")) continue;
                    MethodSig targetSig = new MethodSig(call.name(), call.desc());
                    if (ci.methods.containsKey(targetSig)) {
                        intraEdges.computeIfAbsent(callerSig, k -> new HashSet<>()).add(targetSig);
                    }
                    // Note: inherited helpers (e.g. ContextAwareApi.currentTenantId) are NOT in ci.methods;
                    // we intentionally do NOT fabricate class-level guards for unguarded inherited methods!
                }
                // Follow anonymous/suspend inner classes transitively back to calls on outer class
                Deque<String> innerQ = new ArrayDeque<>(caller.instantiatedInnerClasses);
                Set<String> visitedInner = new HashSet<>(caller.instantiatedInnerClasses);
                while (!innerQ.isEmpty()) {
                    ClassInfo innerCi = classes.get(innerQ.poll());
                    if (innerCi == null) continue;
                    for (MemberRef call : innerCi.calledMethods) {
                        if (call.owner().equals(ci.internalName) && !call.name().startsWith("<")) {
                            MethodSig targetSig = new MethodSig(call.name(), call.desc());
                            if (ci.methods.containsKey(targetSig)) {
                                intraEdges.computeIfAbsent(callerSig, k -> new HashSet<>()).add(targetSig);
                            }
                        }
                    }
                    for (MethodInfo imi : innerCi.methods.values()) {
                        for (String nested : imi.instantiatedInnerClasses) {
                            if (visitedInner.add(nested)) innerQ.add(nested);
                        }
                    }
                }
            }

            // Build reverse edges to trace from guarded targets back to all public/entry-point callers
            Map<MethodSig, Set<MethodSig>> revEdges = new HashMap<>();
            for (var e : intraEdges.entrySet()) {
                for (MethodSig dst : e.getValue()) {
                    revEdges.computeIfAbsent(dst, k -> new HashSet<>()).add(e.getKey());
                }
            }

            // For each entry point (non-private, non-synthetic, non-static, non-<init>, non-bridge),
            // check all reachable same-class guarded methods via intra-class calls!
            Set<String> reportedPairs = new HashSet<>();
            for (var entry : ci.methods.entrySet()) {
                MethodSig entrySig = entry.getKey();
                MethodInfo entryMi = entry.getValue();
                if (entryMi.name.startsWith("<")) continue;
                boolean isSynth = (entryMi.flags & (ClassFile.ACC_SYNTHETIC | ClassFile.ACC_BRIDGE)) != 0;
                boolean isPrivate = (entryMi.flags & ClassFile.ACC_PRIVATE) != 0;
                boolean isStatic = (entryMi.flags & ClassFile.ACC_STATIC) != 0;
                if (isSynth || isPrivate || isStatic) continue;

                // @Scheduled / @EventListener / @PostConstruct run outside HTTP user security context;
                // Wait: calling a @PreAuthorize method from @Scheduled bypasses security silently, which might be intentional OR a bug;
                // wait: we still check standard entry points; only skip <init>/<clinit> and synthetic bridges.
                GuardFormula entryGuard = methodEffectiveGuard.getOrDefault(entrySig, GuardFormula.EMPTY);

                // BFS from entrySig through intraEdges
                Deque<List<MethodSig>> q = new ArrayDeque<>();
                Set<MethodSig> visited = new HashSet<>();
                visited.add(entrySig);
                for (MethodSig next : intraEdges.getOrDefault(entrySig, Set.of())) {
                    if (visited.add(next)) {
                        q.add(List.of(entrySig, next));
                    }
                }

                while (!q.isEmpty()) {
                    List<MethodSig> path = q.poll();
                    MethodSig cur = path.getLast();
                    MethodInfo curMi = ci.methods.get(cur);
                    if (curMi == null) continue;

                    GuardFormula targetGuard = methodEffectiveGuard.get(cur);
                    if (targetGuard != null && !targetGuard.isEmpty()) {
                        // Check if entryGuard entails targetGuard (honoring AuthorityHierarchy!)
                        if (!entryGuard.entails(targetGuard, authorityImplies)) {
                            String pairKey = entrySig.name() + "->" + cur.name();
                            if (reportedPairs.add(pairKey)) {
                                StringBuilder chain = new StringBuilder();
                                for (int k = 0; k < path.size(); k++) {
                                    if (k > 0) chain.append(" -> ");
                                    chain.append(path.get(k).name());
                                }
                                findings.add(new Finding(
                                        R_SEC_SELF, "error", ci.moduleId, ci.internalName, ci.sourceFile,
                                        entryMi.firstLine > 0 ? entryMi.firstLine : ci.firstLine,
                                        ci.internalName.replace('/', '.') + "." + entrySig.name() + "->" + cur.name(),
                                        "Spring AOP security bypass via same-class call (" + chain
                                                + "): caller guard [" + entryGuard.describe()
                                                + "] does not satisfy callee guard [" + targetGuard.describe() + "]"
                                ));
                            }
                        }
                    }

                    // Continue traversing through private helpers, lambdas, $default bridges, and non-private methods
                    for (MethodSig next : intraEdges.getOrDefault(cur, Set.of())) {
                        if (visited.add(next)) {
                            List<MethodSig> nextPath = new ArrayList<>(path.size() + 1);
                            nextPath.addAll(path);
                            nextPath.add(next);
                            q.add(nextPath);
                        }
                    }
                }
            }

            // Also flag @PreAuthorize placed directly on a private method (Spring AOP NEVER proxies private methods!)
            for (var entry : methodExplicitGuard.entrySet()) {
                MethodInfo mi = ci.methods.get(entry.getKey());
                if (mi != null && (mi.flags & ClassFile.ACC_PRIVATE) != 0) {
                    findings.add(new Finding(
                            R_SEC_SELF, "error", ci.moduleId, ci.internalName, ci.sourceFile,
                            mi.firstLine > 0 ? mi.firstLine : ci.firstLine,
                            ci.internalName.replace('/', '.') + "." + mi.name,
                            "@PreAuthorize [" + entry.getValue().describe() + "] on private method '" + mi.name
                                    + "' is never enforced by Spring AOP proxies"
                    ));
                }
            }
        }
    }

    private static List<String> resolveGuardExprs(
            Set<String> annotations, List<String> directExprs, Map<String, List<String>> annToExprs
    ) {
        List<String> out = new ArrayList<>(directExprs);
        for (String a : annotations) {
            List<String> mapped = annToExprs.get(a);
            if (mapped != null) {
                for (String expr : mapped) {
                    if (!out.contains(expr)) out.add(expr);
                }
            }
        }
        return out;
    }

    private static Map<String, Set<String>> buildReaiAuthorityHierarchy(Map<String, ClassInfo> classes) {
        Map<String, Set<String>> direct = new HashMap<>();
        // Explicit edges from no.reai.sec.AuthorityHierarchy
        direct.computeIfAbsent("tenant:kassasystem:operate", k -> new HashSet<>()).add("tenant:kassasystem:read");
        direct.computeIfAbsent("tenant:report:read", k -> new HashSet<>()).add("tenant:financial-report:read");
        direct.computeIfAbsent("tenant:ledger:read", k -> new HashSet<>()).add("tenant:report:read");
        direct.computeIfAbsent("tenant:timesheet:approve", k -> new HashSet<>())
                .addAll(List.of("tenant:timesheet:approve-project", "tenant:timesheet:read"));
        direct.computeIfAbsent("tenant:timesheet:approve-project", k -> new HashSet<>()).add("self:employee:read");
        // Standard :write -> :read implication for all tenant:*:write, self:*:write, user:write, tenant:write
        // Handled dynamically in GuardFormula.expandAtom so any new permission automatically works!
        return direct;
    }

    /**
     * Boolean DNF formula for Spring Security SpEL @PreAuthorize expressions.
     * Supports: and / &&, or / ||, parentheses, hasAuthority, hasAnyAuthority, hasRole, hasAnyRole,
     * isAuthenticated, permitAll, and arbitrary opaque predicates.
     */
    private static final class GuardFormula {
        static final GuardFormula EMPTY = new GuardFormula(List.of(), "");

        // DNF: disjunction of conjunctions (each Set<String> is an AND-clause of normalized atoms)
        final List<Set<String>> dnf;
        final String raw;

        GuardFormula(List<Set<String>> dnf, String raw) {
            this.dnf = dnf;
            this.raw = raw;
        }

        boolean isEmpty() { return dnf.isEmpty(); }
        boolean isPermitAll() {
            return dnf.size() == 1 && dnf.getFirst().size() == 1 && dnf.getFirst().contains("PERMIT_ALL");
        }
        String describe() { return raw.isEmpty() ? "none" : raw; }

        static GuardFormula fromAll(List<String> exprs) {
            if (exprs.isEmpty()) return EMPTY;
            List<Set<String>> combined = null;
            for (String e : exprs) {
                List<Set<String>> parsed = parseSpelToDnf(e);
                combined = (combined == null) ? parsed : andDnf(combined, parsed);
            }
            return new GuardFormula(combined == null ? List.of() : combined, String.join(" and ", exprs));
        }

        boolean entails(GuardFormula target, Map<String, Set<String>> implies) {
            if (target.isEmpty() || target.isPermitAll()) return true;
            if (this.isEmpty() || this.isPermitAll()) return false;
            if (this.raw.equals(target.raw)) return true;

            // Every disjunct C in caller must entail at least one disjunct T in target
            for (Set<String> callerClause : this.dnf) {
                Set<String> expanded = expandClause(callerClause, implies);
                boolean satisfied = false;
                for (Set<String> targetClause : target.dnf) {
                    if (expanded.containsAll(targetClause)) {
                        satisfied = true;
                        break;
                    }
                }
                if (!satisfied) return false;
            }
            return true;
        }

        private static Set<String> expandClause(Set<String> clause, Map<String, Set<String>> implies) {
            Set<String> expanded = new HashSet<>(clause);
            Deque<String> q = new ArrayDeque<>(clause);
            while (!q.isEmpty()) {
                String atom = q.poll();
                if (atom.startsWith("AUTH:")) {
                    String auth = atom.substring(5);
                    if (expanded.add("IS_AUTHENTICATED")) q.add("IS_AUTHENTICATED");
                    // Standard :write -> :read implication when AuthorityHierarchy is present
                    if (!implies.isEmpty() && auth.endsWith(":write")) {
                        String readAtom = "AUTH:" + auth.substring(0, auth.length() - 6) + ":read";
                        if (expanded.add(readAtom)) q.add(readAtom);
                    }
                    Set<String> nexts = implies.get(auth);
                    if (nexts != null) {
                        for (String n : nexts) {
                            String na = "AUTH:" + n;
                            if (expanded.add(na)) q.add(na);
                        }
                    }
                }
            }
            return expanded;
        }

        private static List<Set<String>> andDnf(List<Set<String>> a, List<Set<String>> b) {
            List<Set<String>> out = new ArrayList<>(a.size() * b.size());
            for (Set<String> ca : a) {
                for (Set<String> cb : b) {
                    Set<String> merged = new HashSet<>(ca);
                    merged.addAll(cb);
                    out.add(merged);
                    if (out.size() > 64) return out; // safeguard against exponential blowup
                }
            }
            return out;
        }

        private static List<Set<String>> orDnf(List<Set<String>> a, List<Set<String>> b) {
            List<Set<String>> out = new ArrayList<>(a.size() + b.size());
            out.addAll(a);
            out.addAll(b);
            return out;
        }

        private static List<Set<String>> parseSpelToDnf(String expr) {
            SpelParser p = new SpelParser(expr.trim());
            return p.parseOr();
        }
    }

    private static final class SpelParser {
        private final String s;
        private int pos;

        SpelParser(String s) { this.s = s; }

        List<Set<String>> parseOr() {
            List<Set<String>> left = parseAnd();
            while (true) {
                skipWs();
                if (consumeWord("or") || consumeOp("||")) {
                    left = GuardFormula.orDnf(left, parseAnd());
                } else break;
            }
            return left;
        }

        List<Set<String>> parseAnd() {
            List<Set<String>> left = parsePrimary();
            while (true) {
                skipWs();
                if (consumeWord("and") || consumeOp("&&")) {
                    left = GuardFormula.andDnf(left, parsePrimary());
                } else break;
            }
            return left;
        }

        List<Set<String>> parsePrimary() {
            skipWs();
            if (pos < s.length() && s.charAt(pos) == '(') {
                pos++;
                List<Set<String>> inner = parseOr();
                skipWs();
                if (pos < s.length() && s.charAt(pos) == ')') pos++;
                return inner;
            }
            int start = pos;
            int depth = 0;
            boolean inSingle = false;
            boolean inDouble = false;
            while (pos < s.length()) {
                char c = s.charAt(pos);
                if (inSingle) {
                    if (c == '\'' && (pos == 0 || s.charAt(pos - 1) != '\\')) inSingle = false;
                    pos++;
                } else if (inDouble) {
                    if (c == '"' && (pos == 0 || s.charAt(pos - 1) != '\\')) inDouble = false;
                    pos++;
                } else {
                    if (c == '\'') { inSingle = true; pos++; }
                    else if (c == '"') { inDouble = true; pos++; }
                    else if (c == '(') { depth++; pos++; }
                    else if (c == ')') {
                        if (depth == 0) break;
                        depth--; pos++;
                    } else if (depth == 0 && (peekWord("and") || peekWord("or") || peekOp("&&") || peekOp("||"))) {
                        break;
                    } else {
                        pos++;
                    }
                }
            }
            String atom = s.substring(start, pos).trim();
            return parseAtom(atom);
        }

        private List<Set<String>> parseAtom(String atom) {
            if (atom.isEmpty()) return List.of(Set.of("OPAQUE:empty"));
            if (atom.equals("permitAll()") || atom.equals("permitAll")) return List.of(Set.of("PERMIT_ALL"));
            if (atom.equals("isAuthenticated()") || atom.equals("isFullyAuthenticated()")) return List.of(Set.of("IS_AUTHENTICATED"));
            if (atom.startsWith("hasAuthority(") && atom.endsWith(")")) {
                List<String> args = extractQuotedArgs(atom.substring(13, atom.length() - 1));
                if (args.size() == 1) return List.of(Set.of("AUTH:" + args.getFirst()));
            }
            if (atom.startsWith("hasAnyAuthority(") && atom.endsWith(")")) {
                List<String> args = extractQuotedArgs(atom.substring(16, atom.length() - 1));
                if (!args.isEmpty()) {
                    List<Set<String>> disj = new ArrayList<>();
                    for (String a : args) disj.add(Set.of("AUTH:" + a));
                    return disj;
                }
            }
            if (atom.startsWith("hasRole(") && atom.endsWith(")")) {
                List<String> args = extractQuotedArgs(atom.substring(8, atom.length() - 1));
                if (args.size() == 1) {
                    String r = args.getFirst();
                    if (!r.startsWith("ROLE_")) r = "ROLE_" + r;
                    return List.of(Set.of("AUTH:" + r));
                }
            }
            if (atom.startsWith("hasAnyRole(") && atom.endsWith(")")) {
                List<String> args = extractQuotedArgs(atom.substring(11, atom.length() - 1));
                if (!args.isEmpty()) {
                    List<Set<String>> disj = new ArrayList<>();
                    for (String r : args) {
                        if (!r.startsWith("ROLE_")) r = "ROLE_" + r;
                        disj.add(Set.of("AUTH:" + r));
                    }
                    return disj;
                }
            }
            return List.of(Set.of("EXPR:" + atom.replaceAll("\\s+", " ")));
        }

        private static List<String> extractQuotedArgs(String inner) {
            List<String> out = new ArrayList<>();
            int i = 0;
            while (i < inner.length()) {
                char c = inner.charAt(i);
                if (c == '\'' || c == '"') {
                    int end = inner.indexOf(c, i + 1);
                    if (end > i) {
                        out.add(inner.substring(i + 1, end));
                        i = end + 1;
                        continue;
                    }
                }
                i++;
            }
            return out;
        }

        private void skipWs() { while (pos < s.length() && Character.isWhitespace(s.charAt(pos))) pos++; }

        private boolean peekWord(String w) {
            int len = w.length();
            if (pos + len > s.length()) return false;
            if (!s.regionMatches(true, pos, w, 0, len)) return false;
            boolean leftOk = pos == 0 || !Character.isLetterOrDigit(s.charAt(pos - 1));
            boolean rightOk = pos + len == s.length() || !Character.isLetterOrDigit(s.charAt(pos + len));
            return leftOk && rightOk;
        }

        private boolean consumeWord(String w) {
            if (!peekWord(w)) return false;
            pos += w.length();
            return true;
        }

        private boolean peekOp(String op) { return s.startsWith(op, pos); }

        private boolean consumeOp(String op) {
            if (!peekOp(op)) return false;
            pos += op.length();
            return true;
        }
    }

    // ===== Pass 2 Rule 3: unused-injected-dependency =====
    private static Set<String> runUnusedInjectedDependency(
            Map<String, ClassInfo> classes, Set<String> scopeModules, List<Finding> findings
    ) {
        Set<String> reportedKeys = new HashSet<>();
        Set<String> beanAnns = resolveMetaAnnotations(classes, SPRING_BEAN_INJECTION_TARGET_ANNS);

        // Index all field reads across all classes (handles inner/nested/lambda/companion nestmate reads!)
        Set<MemberRef> allReadFields = new HashSet<>();
        for (ClassInfo ci : classes.values()) {
            allReadFields.addAll(ci.readFields);
        }

        for (ClassInfo ci : classes.values()) {
            if (ci.isGenerated || ci.isInterface || ci.isAnnotation || ci.isEnum || ci.isDataClass || ci.isRecord) continue;
            if (!scopeModules.isEmpty() && !scopeModules.contains(ci.moduleId)) continue;
            if (ci.internalName.contains("$")) continue;
            if (!hasAny(ci.classAnnotations, beanAnns)) continue;
            if (ci.classAnnotations.contains("Lorg/springframework/boot/context/properties/ConfigurationProperties;")) continue;

            for (FieldInfo fi : ci.fields.values()) {
                if ((fi.flags & ClassFile.ACC_PRIVATE) == 0) continue;
                if ((fi.flags & ClassFile.ACC_FINAL) == 0) continue;
                if ((fi.flags & (ClassFile.ACC_STATIC | ClassFile.ACC_SYNTHETIC)) != 0) continue;
                if (fi.name.startsWith("$") || fi.name.equals("serialVersionUID")) continue;
                if (!fi.assignedInInit) continue;
                if (UNUSED_DEP_IGNORED_TYPES.contains(fi.desc)) continue;
                // Must be an object/interface reference (dependency), not a primitive config flag
                if (!fi.desc.startsWith("L")) continue;

                MemberRef ref = new MemberRef(ci.internalName, fi.name, fi.desc);
                if (!allReadFields.contains(ref)) {
                    String simpleType = prettyType(fi.desc);
                    findings.add(new Finding(
                            R_UNUSED_DEP, "warning", ci.moduleId, ci.internalName, ci.sourceFile,
                            fi.initAssignLine > 0 ? fi.initAssignLine : ci.firstLine,
                            ci.internalName.replace('/', '.') + "." + fi.name,
                            "Injected dependency '" + fi.name + "' (" + simpleType + ") is assigned in constructor but never read"
                    ));
                    reportedKeys.add(ci.internalName + "." + fi.name);
                }
            }
        }
        return reportedKeys;
    }

    // ===== Pass 2 Rule 2: unused-symbol =====
    private static void runUnusedSymbol(
            Map<String, ClassInfo> classes,
            Set<String> serviceClasses,
            Set<String> reportedUnusedDeps,
            Set<String> scopeModules,
            List<Finding> findings
    ) {
        // Determine whether this workspace is an application (has @SpringBootApplication or main()) vs standalone library
        boolean isApplicationWorkspace = false;
        for (ClassInfo ci : classes.values()) {
            if (ci.isSpringBootApp || ci.hasMain) {
                isApplicationWorkspace = true;
                break;
            }
        }

        Set<String> entryClassAnns = resolveMetaAnnotations(classes, ENTRY_POINT_CLASS_ANNS);
        Set<String> entryMethodAnns = resolveMetaAnnotations(classes, ENTRY_POINT_METHOD_ANNS);

        // Build subtype/supertype graph across workspace
        Map<String, Set<String>> subtypes = new HashMap<>();
        Map<String, Set<String>> supertypes = new HashMap<>();
        for (ClassInfo ci : classes.values()) {
            if (ci.superName != null && !ci.superName.equals("java/lang/Object")) {
                supertypes.computeIfAbsent(ci.internalName, k -> new HashSet<>()).add(ci.superName);
                subtypes.computeIfAbsent(ci.superName, k -> new HashSet<>()).add(ci.internalName);
            }
            for (String iface : ci.interfaces) {
                supertypes.computeIfAbsent(ci.internalName, k -> new HashSet<>()).add(iface);
                subtypes.computeIfAbsent(iface, k -> new HashSet<>()).add(ci.internalName);
            }
        }

        // Collect all referenced classes, called methods, read fields, and DTO types across ALL classes (including generated!)
        Set<String> usedClasses = new HashSet<>(serviceClasses);
        Set<MemberRef> directlyCalledMethods = new HashSet<>();
        Set<MemberRef> allReadFields = new HashSet<>();
        Set<String> dtoClasses = new HashSet<>();

        for (ClassInfo ci : classes.values()) {
            usedClasses.addAll(ci.referencedClasses);
            usedClasses.addAll(ci.referencedStringClasses);
            directlyCalledMethods.addAll(ci.calledMethods);
            allReadFields.addAll(ci.readFields);
            dtoClasses.addAll(ci.dtoReferencedTypes);

            // Outer class is used if any inner/companion class is referenced
            int dollar = ci.internalName.indexOf('$');
            if (dollar > 0 && usedClasses.contains(ci.internalName)) {
                usedClasses.add(ci.internalName.substring(0, dollar));
            }
        }
        // Second pass for outer classes whose inner classes got added
        for (String cls : new ArrayList<>(usedClasses)) {
            int dollar = cls.indexOf('$');
            if (dollar > 0) usedClasses.add(cls.substring(0, dollar));
        }

        // Propagate DTO status to referenced field types of DTOs (nested DTOs!)
        Deque<String> dtoQueue = new ArrayDeque<>();
        for (ClassInfo ci : classes.values()) {
            if (ci.isDataClass || ci.isRecord || ci.isEnum || isJacksonOrModelClass(ci) || dtoClasses.contains(ci.internalName)) {
                if (dtoClasses.add(ci.internalName)) dtoQueue.add(ci.internalName);
            }
        }
        while (!dtoQueue.isEmpty()) {
            String cur = dtoQueue.poll();
            ClassInfo ci = classes.get(cur);
            if (ci == null) continue;
            for (FieldInfo fi : ci.fields.values()) {
                String ft = descToInternal(fi.desc);
                if (ft != null && classes.containsKey(ft) && dtoClasses.add(ft)) {
                    dtoQueue.add(ft);
                }
            }
            for (String sub : subtypes.getOrDefault(cur, Set.of())) {
                if (dtoClasses.add(sub)) dtoQueue.add(sub);
            }
        }

        // Propagate called methods UP and DOWN the workspace inheritance hierarchy
        Set<MemberRef> calledMethods = new HashSet<>(directlyCalledMethods);
        Map<String, Set<String>> transSubtypesCache = new HashMap<>();
        Map<String, Set<String>> transSupertypesCache = new HashMap<>();
        for (MemberRef ref : directlyCalledMethods) {
            if (ref.name().startsWith("<")) continue;
            for (String sub : transitiveClosure(ref.owner(), subtypes, transSubtypesCache)) {
                ClassInfo subCi = classes.get(sub);
                if (subCi != null && subCi.methods.containsKey(new MethodSig(ref.name(), ref.desc()))) {
                    calledMethods.add(new MemberRef(sub, ref.name(), ref.desc()));
                }
            }
            for (String sup : transitiveClosure(ref.owner(), supertypes, transSupertypesCache)) {
                ClassInfo supCi = classes.get(sup);
                if (supCi != null && supCi.methods.containsKey(new MethodSig(ref.name(), ref.desc()))) {
                    calledMethods.add(new MemberRef(sup, ref.name(), ref.desc()));
                }
            }
        }

        // Check each in-scope, non-generated class
        for (ClassInfo ci : classes.values()) {
            if (ci.isGenerated) continue;
            if (!scopeModules.isEmpty() && !scopeModules.contains(ci.moduleId)) continue;
            if ((ci.flags & ClassFile.ACC_SYNTHETIC) != 0) continue;
            if (ci.internalName.contains("$")) continue; // skip anonymous/lambda/companion/nested classes as separate top-level class findings

            boolean isPublicClass = (ci.flags & ClassFile.ACC_PUBLIC) != 0;
            boolean isEntryClass = hasAny(ci.classAnnotations, entryClassAnns)
                    || ci.hasMain || ci.isSpringBootApp
                    || serviceClasses.contains(ci.internalName)
                    || hasAnyEntryMethodAnnotation(ci, entryMethodAnns)
                    || implementsExternalFrameworkSpi(ci, supertypes, transSupertypesCache, classes);

            boolean classUsed = isEntryClass || usedClasses.contains(ci.internalName) || anyMemberCalled(ci, calledMethods);

            // In library workspaces (no SpringBootApplication/main), don't flag public API classes
            if (!classUsed && (isApplicationWorkspace || !isPublicClass)) {
                // Skip Kotlin *Kt file facades if they have no non-synthetic methods or are pure const-val holders
                if (ci.internalName.endsWith("Kt") && isConstOnlyKtFacade(ci)) continue;
                // Skip pure constant holder classes/objects
                if (isPureConstantHolder(ci)) continue;

                findings.add(new Finding(
                        R_UNUSED_SYM, "warning", ci.moduleId, ci.internalName, ci.sourceFile, ci.firstLine,
                        ci.internalName.replace('/', '.'),
                        "Unused class '" + simpleClassName(ci.internalName) + "' is never referenced across any module"
                ));
                continue; // Do not also report every method/field inside an unused class!
            }

            // Skip members of DTOs, enums, annotations, records
            boolean isDto = dtoClasses.contains(ci.internalName);
            if (ci.isEnum || ci.isAnnotation || ci.isRecord) continue;

            boolean extendsUnknownExternal = hasExternalNonObjectSupertype(ci, supertypes, transSupertypesCache, classes);

            // Check methods
            for (MethodInfo mi : ci.methods.values()) {
                if (mi.name.startsWith("<") || mi.name.contains("$")) continue;
                if ((mi.flags & (ClassFile.ACC_SYNTHETIC | ClassFile.ACC_BRIDGE | ClassFile.ACC_ABSTRACT | ClassFile.ACC_NATIVE)) != 0) continue;
                if (STANDARD_OBJECT_METHODS.contains(mi.name)) continue;
                if (KOTLIN_SYNTHETIC_METHOD_NAMES.contains(mi.name)) continue;
                if (COMPONENT_METHOD_PAT.matcher(mi.name).matches()) continue;
                if (mi.isInlineMarker) continue;
                if (mi.name.equals("main")) continue;
                if (hasAny(mi.annotations, entryMethodAnns) || hasHttpExchangeAnn(mi.annotations)) continue;

                boolean isPrivate = (mi.flags & ClassFile.ACC_PRIVATE) != 0;
                // Library workspaces: only report private unused methods (public/internal may be external API)
                if (!isApplicationWorkspace && !isPrivate) continue;
                // On DTOs, skip getters/setters
                if (isDto && isPropertyGetterOrSetter(mi.name)) continue;
                // If class extends/implements an external library/JDK type, conservatively skip non-private methods
                // unless we can confirm it doesn't override a JDK method (and for non-JDK external types, skip non-private)
                if (!isPrivate && extendsUnknownExternal) continue;
                if (!isPrivate && overridesJdkMethod(ci, mi, supertypes, transSupertypesCache)) continue;
                // Check if overriding a workspace supertype method
                if (!isPrivate && overridesWorkspaceMethod(ci, mi, supertypes, transSupertypesCache, classes)) continue;

                MemberRef ref = new MemberRef(ci.internalName, mi.name, mi.desc);
                if (!calledMethods.contains(ref)) {
                    // Check if a $default bridge for this method was called (already edges back, double-check)
                    if (calledMethods.stream().anyMatch(r -> r.owner().equals(ci.internalName) && r.name().equals(mi.name + "$default"))) {
                        continue;
                    }
                    // Skip Kotlin property getter/setter if it's a trivial accessor (including lateinit, by lazy, non-null setters, and top-level *Kt val getters whose backing field is read)
                    if (isPropertyGetterOrSetter(mi.name) && mi.isTrivialAccessor && !isPrivate) {
                        if ((mi.flags & ClassFile.ACC_STATIC) == 0 || allReadFields.contains(mi.trivialAccessorField)) {
                            continue;
                        }
                    }
                    findings.add(new Finding(
                            R_UNUSED_SYM, "warning", ci.moduleId, ci.internalName, ci.sourceFile,
                            mi.firstLine > 0 ? mi.firstLine : ci.firstLine,
                            ci.internalName.replace('/', '.') + "." + mi.name,
                            "Unused " + (isPrivate ? "private " : "") + "method '" + mi.name + "' is never called"
                    ));
                }
            }

            // Check private fields (excluding DTOs, constants, injected deps already reported by Rule 3)
            if (isDto) continue;
            for (FieldInfo fi : ci.fields.values()) {
                if ((fi.flags & ClassFile.ACC_PRIVATE) == 0) continue;
                if ((fi.flags & ClassFile.ACC_SYNTHETIC) != 0) continue;
                if (fi.hasConstantValue) continue; // compile-time inlined const val / static final primitive/String
                if (fi.name.startsWith("$") || fi.name.equals("serialVersionUID")
                        || fi.name.equals("INSTANCE") || fi.name.equals("Companion")) continue;
                if (reportedUnusedDeps.contains(ci.internalName + "." + fi.name)) continue;
                if (hasSerializationAnnotation(fi.annotations)) continue;

                MemberRef ref = new MemberRef(ci.internalName, fi.name, fi.desc);
                if (!allReadFields.contains(ref)) {
                    findings.add(new Finding(
                            R_UNUSED_SYM, "warning", ci.moduleId, ci.internalName, ci.sourceFile,
                            fi.initAssignLine > 0 ? fi.initAssignLine : ci.firstLine,
                            ci.internalName.replace('/', '.') + "." + fi.name,
                            "Unused private field '" + fi.name + "' (" + prettyType(fi.desc) + ") is never read"
                    ));
                }
            }
        }
    }

    private static boolean anyMemberCalled(ClassInfo ci, Set<MemberRef> calledMethods) {
        for (MethodInfo mi : ci.methods.values()) {
            if (calledMethods.contains(new MemberRef(ci.internalName, mi.name, mi.desc))) return true;
        }
        return false;
    }

    private static boolean isConstOnlyKtFacade(ClassInfo ci) {
        for (MethodInfo mi : ci.methods.values()) {
            if (!mi.name.startsWith("<") && (mi.flags & ClassFile.ACC_SYNTHETIC) == 0) return false;
        }
        return true;
    }

    private static boolean isPureConstantHolder(ClassInfo ci) {
        boolean hasConst = false;
        for (FieldInfo fi : ci.fields.values()) {
            if (fi.hasConstantValue) hasConst = true;
        }
        if (!hasConst) return false;
        for (MethodInfo mi : ci.methods.values()) {
            if (!mi.name.startsWith("<") && (mi.flags & ClassFile.ACC_SYNTHETIC) == 0) return false;
        }
        return true;
    }

    private static boolean isJacksonOrModelClass(ClassInfo ci) {
        for (String a : ci.classAnnotations) {
            if (a.contains("jackson") || a.contains("XmlRootElement") || a.contains("XmlType")
                    || a.contains("ConfigurationProperties") || a.contains("Entity")
                    || a.contains("Embeddable") || a.contains("MappedSuperclass")
                    || a.contains("Schema") || a.contains("Serializable")) {
                return true;
            }
        }
        for (FieldInfo fi : ci.fields.values()) {
            if (hasSerializationAnnotation(fi.annotations)) return true;
        }
        for (MethodInfo mi : ci.methods.values()) {
            if (hasSerializationAnnotation(mi.annotations)) return true;
        }
        return false;
    }

    private static boolean hasAnyEntryMethodAnnotation(ClassInfo ci, Set<String> entryMethodAnns) {
        for (MethodInfo mi : ci.methods.values()) {
            if (hasAny(mi.annotations, entryMethodAnns) || hasHttpExchangeAnn(mi.annotations)) return true;
            for (String a : mi.annotations) {
                if (a.startsWith("Lno/beint/riss/")) return true;
            }
        }
        return false;
    }

    private static boolean hasSerializationAnnotation(Set<String> anns) {
        for (String a : anns) {
            if (a.contains("jackson") || a.contains("Json") || a.contains("Xml") || a.contains("Column") || a.contains("Id;")) {
                return true;
            }
        }
        return false;
    }

    private static boolean hasHttpExchangeAnn(Set<String> anns) {
        for (String a : anns) {
            if (a.startsWith("Lorg/springframework/web/service/annotation/") && a.endsWith("Exchange;")) return true;
            if (a.contains("McpTool") || a.contains("McpResource") || a.contains("McpPrompt")) return true;
        }
        return false;
    }

    private static boolean implementsExternalFrameworkSpi(
            ClassInfo ci, Map<String, Set<String>> supertypes,
            Map<String, Set<String>> cache, Map<String, ClassInfo> classes
    ) {
        for (String sup : transitiveClosure(ci.internalName, supertypes, cache)) {
            if (classes.containsKey(sup)) continue;
            if (sup.startsWith("org/springframework/") || sup.startsWith("jakarta/servlet/")
                    || sup.startsWith("com/fasterxml/jackson/") || sup.startsWith("tools/jackson/")
                    || sup.startsWith("io/micrometer/") || sup.startsWith("org/flywaydb/")
                    || sup.startsWith("org/junit/")) {
                return true;
            }
        }
        return false;
    }

    private static boolean hasExternalNonObjectSupertype(
            ClassInfo ci, Map<String, Set<String>> supertypes,
            Map<String, Set<String>> cache, Map<String, ClassInfo> classes
    ) {
        for (String sup : transitiveClosure(ci.internalName, supertypes, cache)) {
            if (sup.equals("java/lang/Object") || sup.equals("java/io/Serializable")) continue;
            if (!classes.containsKey(sup) && !sup.startsWith("java/") && !sup.startsWith("javax/")) {
                return true;
            }
        }
        return false;
    }

    private static boolean overridesJdkMethod(
            ClassInfo ci, MethodInfo mi, Map<String, Set<String>> supertypes, Map<String, Set<String>> cache
    ) {
        for (String sup : transitiveClosure(ci.internalName, supertypes, cache)) {
            if (!sup.startsWith("java/") && !sup.startsWith("javax/")) continue;
            try {
                Class<?> c = Class.forName(sup.replace('/', '.'), false, ClassLoader.getPlatformClassLoader());
                for (Method m : c.getMethods()) {
                    if (m.getName().equals(mi.name)) return true;
                }
            } catch (Throwable ignored) {}
        }
        return false;
    }

    private static boolean overridesWorkspaceMethod(
            ClassInfo ci, MethodInfo mi, Map<String, Set<String>> supertypes,
            Map<String, Set<String>> cache, Map<String, ClassInfo> classes
    ) {
        MethodSig sig = new MethodSig(mi.name, mi.desc);
        for (String sup : transitiveClosure(ci.internalName, supertypes, cache)) {
            ClassInfo sci = classes.get(sup);
            if (sci != null && sci.methods.containsKey(sig)) return true;
        }
        return false;
    }

    private static boolean isPropertyGetterOrSetter(String name) {
        if (name.startsWith("get") && name.length() > 3 && Character.isUpperCase(name.charAt(3))) return true;
        if (name.startsWith("is") && name.length() > 2 && Character.isUpperCase(name.charAt(2))) return true;
        return name.startsWith("set") && name.length() > 3 && Character.isUpperCase(name.charAt(3));
    }

    private static MemberRef findTrivialPropertyAccessorField(String owner, String mname, int flags, List<CodeElement> elements) {
        if (!isPropertyGetterOrSetter(mname)) return null;
        int realOps = 0;
        MemberRef fieldRef = null;
        for (CodeElement el : elements) {
            if (el instanceof LineNumber || el instanceof LocalVariable || el instanceof LocalVariableType || el instanceof LabelTarget) continue;
            realOps++;
            if (realOps > 14) return null;
            if (el instanceof FieldInstruction fi && fi.owner().asInternalName().equals(owner)) {
                fieldRef = new MemberRef(owner, fi.name().stringValue(), fi.type().stringValue());
            } else if (el instanceof InvokeInstruction inv) {
                String to = inv.owner().asInternalName();
                String tn = inv.name().stringValue();
                boolean allowed = to.equals("kotlin/jvm/internal/Intrinsics")
                        || (to.equals("kotlin/Lazy") && tn.equals("getValue"))
                        || (to.equals("kotlin/properties/ReadOnlyProperty") && tn.equals("getValue"))
                        || (to.equals("kotlin/properties/ReadWriteProperty") && (tn.equals("getValue") || tn.equals("setValue")));
                if (!allowed) return null;
            }
        }
        return fieldRef;
    }

    private static void retagStackAndLocalsPairKey(Deque<Val> stack, Map<Integer, Val> locals, Val oldRef, String pairKey) {
        Val updated = oldRef.withPairKey(pairKey);
        List<Val> items = new ArrayList<>(stack);
        stack.clear();
        for (int i = items.size() - 1; i >= 0; i--) {
            Val v = items.get(i);
            stack.push(v == oldRef ? updated : v);
        }
        for (var e : locals.entrySet()) {
            if (e.getValue() == oldRef) e.setValue(updated);
        }
    }

    // ===== Helpers =====
    private static Set<String> resolveMetaAnnotations(Map<String, ClassInfo> classes, Set<String> base) {
        Set<String> resolved = new HashSet<>(base);
        Map<String, Set<String>> reverse = new HashMap<>();
        for (ClassInfo ci : classes.values()) {
            if (!ci.isAnnotation) continue;
            String desc = "L" + ci.internalName + ";";
            for (String meta : ci.classAnnotations) {
                reverse.computeIfAbsent(meta, k -> new HashSet<>()).add(desc);
            }
        }
        Deque<String> q = new ArrayDeque<>(resolved);
        while (!q.isEmpty()) {
            String cur = q.poll();
            Set<String> deps = reverse.get(cur);
            if (deps == null) continue;
            for (String d : deps) {
                if (resolved.add(d)) q.add(d);
            }
        }
        return resolved;
    }

    private static Set<String> transitiveClosure(String start, Map<String, Set<String>> graph, Map<String, Set<String>> cache) {
        Set<String> cached = cache.get(start);
        if (cached != null) return cached;
        Set<String> visited = new HashSet<>();
        Deque<String> q = new ArrayDeque<>(graph.getOrDefault(start, Set.of()));
        while (!q.isEmpty()) {
            String cur = q.poll();
            if (visited.add(cur)) {
                q.addAll(graph.getOrDefault(cur, Set.of()));
            }
        }
        cache.put(start, visited);
        return visited;
    }

    private static boolean hasAny(Set<String> a, Set<String> b) {
        for (String s : a) if (b.contains(s)) return true;
        return false;
    }

    private static void collectTypesFromMethodDesc(MethodModel method, Set<String> out) {
        var mtd = method.methodTypeSymbol();
        for (ClassDesc p : mtd.parameterList()) {
            String in = descToInternal(p.descriptorString());
            if (in != null) out.add(in);
        }
        String ret = descToInternal(mtd.returnType().descriptorString());
        if (ret != null) out.add(ret);
        method.findAttribute(Attributes.signature()).ifPresent(sig -> {
            var m = INTERNAL_DESC_PAT.matcher(sig.signature().stringValue());
            while (m.find()) out.add(m.group(1));
        });
    }

    private static void collectConstantClassFromPrev(List<CodeElement> elements, int invokeIdx, Set<String> out) {
        for (int j = Math.max(0, invokeIdx - 4); j < invokeIdx; j++) {
            if (elements.get(j) instanceof ConstantInstruction ci && ci.constantValue() instanceof ClassDesc cd) {
                String in = descToInternal(cd.descriptorString());
                if (in != null) out.add(in);
            }
        }
    }

    private static int findFirstLine(List<CodeElement> elements) {
        for (CodeElement el : elements) {
            if (el instanceof LineNumber ln && ln.line() > 0) return ln.line();
        }
        return 0;
    }

    private static String firstStringElem(Annotation ann, String name) {
        for (var el : ann.elements()) {
            if (el.name().stringValue().equals(name) && el.value() instanceof AnnotationValue.OfString os) {
                return os.stringValue();
            }
        }
        return null;
    }

    private static String descToInternal(String desc) {
        if (desc == null) return null;
        if (desc.startsWith("L") && desc.endsWith(";")) return desc.substring(1, desc.length() - 1);
        return null;
    }

    private static String prettyType(String desc) {
        if (desc.startsWith("[")) return prettyType(desc.substring(1)) + "[]";
        return switch (desc) {
            case "B" -> "Byte";
            case "C" -> "Char";
            case "D" -> "Double";
            case "F" -> "Float";
            case "I" -> "Int";
            case "J" -> "Long";
            case "S" -> "Short";
            case "Z" -> "Boolean";
            default -> {
                String in = descToInternal(desc);
                if (in == null) yield desc;
                int slash = in.lastIndexOf('/');
                yield slash >= 0 ? in.substring(slash + 1) : in;
            }
        };
    }

    private static String simpleClassName(String internalName) {
        int slash = internalName.lastIndexOf('/');
        return slash >= 0 ? internalName.substring(slash + 1) : internalName;
    }

    private static String typeKindToDesc(TypeKind tk) {
        return switch (tk) {
            case LONG -> "J";
            case DOUBLE -> "D";
            case INT -> "I";
            case FLOAT -> "F";
            case BYTE -> "B";
            case CHAR -> "C";
            case SHORT -> "S";
            case BOOLEAN -> "Z";
            default -> "UNKNOWN";
        };
    }

    private static Val pop1(Deque<Val> stack) {
        return stack.isEmpty() ? Val.UNKNOWN : stack.pop();
    }

    private static void simulateStackOp(Deque<Val> stack, Opcode op) {
        switch (op) {
            case POP -> pop1(stack);
            case POP2 -> {
                Val v1 = pop1(stack);
                if (!v1.wide) pop1(stack);
            }
            case DUP -> {
                Val v1 = pop1(stack);
                stack.push(v1);
                stack.push(v1);
            }
            case DUP_X1 -> {
                Val v1 = pop1(stack), v2 = pop1(stack);
                stack.push(v1); stack.push(v2); stack.push(v1);
            }
            case DUP_X2 -> {
                Val v1 = pop1(stack), v2 = pop1(stack);
                if (v2.wide) {
                    stack.push(v1); stack.push(v2); stack.push(v1);
                } else {
                    Val v3 = pop1(stack);
                    stack.push(v1); stack.push(v3); stack.push(v2); stack.push(v1);
                }
            }
            case DUP2 -> {
                Val v1 = pop1(stack);
                if (v1.wide) {
                    stack.push(v1); stack.push(v1);
                } else {
                    Val v2 = pop1(stack);
                    stack.push(v2); stack.push(v1); stack.push(v2); stack.push(v1);
                }
            }
            case DUP2_X1 -> {
                Val v1 = pop1(stack);
                if (v1.wide) {
                    Val v2 = pop1(stack);
                    stack.push(v1); stack.push(v2); stack.push(v1);
                } else {
                    Val v2 = pop1(stack), v3 = pop1(stack);
                    stack.push(v2); stack.push(v1); stack.push(v3); stack.push(v2); stack.push(v1);
                }
            }
            case DUP2_X2 -> {
                Val v1 = pop1(stack);
                if (v1.wide) {
                    Val v2 = pop1(stack);
                    if (v2.wide) {
                        stack.push(v1); stack.push(v2); stack.push(v1);
                    } else {
                        Val v3 = pop1(stack);
                        stack.push(v1); stack.push(v3); stack.push(v2); stack.push(v1);
                    }
                } else {
                    Val v2 = pop1(stack), v3 = pop1(stack);
                    if (v3.wide) {
                        stack.push(v2); stack.push(v1); stack.push(v3); stack.push(v2); stack.push(v1);
                    } else {
                        Val v4 = pop1(stack);
                        stack.push(v2); stack.push(v1); stack.push(v4); stack.push(v3); stack.push(v2); stack.push(v1);
                    }
                }
            }
            case SWAP -> {
                Val v1 = pop1(stack), v2 = pop1(stack);
                stack.push(v1); stack.push(v2);
            }
            default -> {}
        }
    }

    private static void simulateOperator(Deque<Val> stack, OperatorInstruction oi) {
        Opcode op = oi.opcode();
        switch (op) {
            case ARRAYLENGTH -> { pop1(stack); stack.push(Val.PRIM); }
            case INEG, LNEG, FNEG, DNEG -> {
                pop1(stack);
                stack.push(Val.ofType(typeKindToDesc(oi.typeKind())));
            }
            case LCMP, FCMPL, FCMPG, DCMPL, DCMPG -> {
                pop1(stack); pop1(stack); stack.push(Val.PRIM);
            }
            default -> {
                // Binary arithmetic/bitwise ops
                pop1(stack); pop1(stack);
                stack.push(Val.ofType(typeKindToDesc(oi.typeKind())));
            }
        }
    }

    private static int branchPopCount(Opcode op) {
        return switch (op) {
            case IFEQ, IFNE, IFLT, IFGE, IFGT, IFLE, IFNULL, IFNONNULL -> 1;
            case IF_ICMPEQ, IF_ICMPNE, IF_ICMPLT, IF_ICMPGE, IF_ICMPGT, IF_ICMPLE, IF_ACMPEQ, IF_ACMPNE -> 2;
            default -> 0;
        };
    }

    private static void saveFrame(Map<Label, FrameState> saved, Label target, Deque<Val> stack, Map<Integer, Val> locals) {
        List<Val> stList = new ArrayList<>(stack);
        FrameState existing = saved.get(target);
        if (existing == null) {
            saved.put(target, new FrameState(stList, locals));
        } else {
            mergeLocals(existing.locals, locals);
            if (existing.stack.size() == stList.size()) {
                for (int i = 0; i < stList.size(); i++) {
                    if (!existing.stack.get(i).type.equals(stList.get(i).type)) {
                        existing.stack.set(i, Val.UNKNOWN);
                    }
                }
            }
        }
    }

    private static void mergeFrame(Deque<Val> stack, Map<Integer, Val> locals, FrameState other) {
        mergeLocals(locals, other.locals);
        List<Val> cur = new ArrayList<>(stack);
        if (cur.size() == other.stack.size()) {
            stack.clear();
            for (int i = cur.size() - 1; i >= 0; i--) {
                Val a = cur.get(i), b = other.stack.get(i);
                stack.push(a.type.equals(b.type) ? a : Val.UNKNOWN);
            }
        }
    }

    private static void mergeLocals(Map<Integer, Val> dst, Map<Integer, Val> src) {
        for (var e : src.entrySet()) {
            Val cur = dst.get(e.getKey());
            if (cur == null) {
                dst.put(e.getKey(), e.getValue());
            } else if (!cur.type.equals(e.getValue().type)) {
                dst.put(e.getKey(), Val.UNKNOWN);
            }
        }
    }

    // ===== JSON Serialization =====
    private static String serializeResult(int classesAnalyzed, List<Finding> findings) {
        StringBuilder sb = new StringBuilder(Math.max(128, findings.size() * 180));
        sb.append("{\"classes_analyzed\":").append(classesAnalyzed).append(",\"findings\":[");
        for (int i = 0; i < findings.size(); i++) {
            Finding f = findings.get(i);
            if (i > 0) sb.append(',');
            sb.append("{\"rule\":\"").append(esc(f.rule())).append("\"");
            sb.append(",\"severity\":\"").append(esc(f.severity())).append("\"");
            sb.append(",\"module\":\"").append(esc(f.module())).append("\"");
            sb.append(",\"class_name\":\"").append(esc(f.className())).append("\"");
            sb.append(",\"source_file\":\"").append(esc(f.sourceFile())).append("\"");
            sb.append(",\"line\":").append(f.line());
            sb.append(",\"symbol\":\"").append(esc(f.symbol())).append("\"");
            sb.append(",\"message\":\"").append(esc(f.message())).append("\"}");
        }
        sb.append("]}");
        return sb.toString();
    }

    private static String esc(String s) {
        if (s == null) return "";
        StringBuilder sb = new StringBuilder(s.length() + 8);
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            switch (c) {
                case '"' -> sb.append("\\\"");
                case '\\' -> sb.append("\\\\");
                case '\n' -> sb.append("\\n");
                case '\r' -> sb.append("\\r");
                case '\t' -> sb.append("\\t");
                default -> {
                    if (c < 0x20) sb.append(String.format("\\u%04x", (int) c));
                    else sb.append(c);
                }
            }
        }
        return sb.toString();
    }

    private static String asString(Object o) {
        return o == null ? "" : String.valueOf(o);
    }

    private static List<String> asStringList(Object o) {
        if (!(o instanceof List<?> l)) return Collections.emptyList();
        List<String> out = new ArrayList<>(l.size());
        for (Object item : l) out.add(String.valueOf(item));
        return out;
    }
}
