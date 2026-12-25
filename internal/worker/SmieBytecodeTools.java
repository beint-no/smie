import java.io.*;
import java.lang.classfile.*;
import java.lang.classfile.attribute.*;
import java.lang.classfile.constantpool.*;
import java.lang.constant.ClassDesc;
import java.lang.reflect.AccessFlag;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.util.*;
import java.util.concurrent.ConcurrentHashMap;
import java.util.jar.JarFile;
import java.util.regex.Pattern;

/** Reads compiled classes: the Spring component index, the conventions check and the module dependency check. */
public final class SmieBytecodeTools {

    // Spring MVC routes, for the conventions check
    private static final String REQUEST_MAPPING = "Lorg/springframework/web/bind/annotation/RequestMapping;";
    private static final Map<String, Set<String>> MAPPING_ANNOTATIONS = Map.of(
            "Lorg/springframework/web/bind/annotation/GetMapping;", Set.of("GET"),
            "Lorg/springframework/web/bind/annotation/PostMapping;", Set.of("POST"),
            "Lorg/springframework/web/bind/annotation/PutMapping;", Set.of("PUT"),
            "Lorg/springframework/web/bind/annotation/PatchMapping;", Set.of("PATCH"),
            "Lorg/springframework/web/bind/annotation/DeleteMapping;", Set.of("DELETE"),
            REQUEST_MAPPING, Set.of()
    );
    private static final Pattern REPEATED_SLASHES = Pattern.compile("/+");

    private static List<String> classPrefixes(ClassModel model) {
        var attr = model.findAttribute(Attributes.runtimeVisibleAnnotations());
        if (attr.isEmpty()) return List.of("");
        for (var ann : attr.get().annotations()) {
            if (REQUEST_MAPPING.equals(ann.className().stringValue())) return paths(ann);
        }
        return List.of("");
    }

    private static List<String> paths(Annotation ann) {
        var values = new LinkedHashSet<String>();
        for (var el : ann.elements()) {
            var name = el.name().stringValue();
            if (!name.equals("value") && !name.equals("path")) continue;
            collectStrings(el.value(), values);
        }
        return values.isEmpty() ? List.of("") : List.copyOf(values);
    }

    private static void collectStrings(AnnotationValue value, Set<String> out) {
        if (value instanceof AnnotationValue.OfString str) out.add(str.stringValue());
        else if (value instanceof AnnotationValue.OfArray arr) {
            for (var item : arr.values()) collectStrings(item, out);
        }
    }

    private static String combine(String prefix, String path) {
        var j = REPEATED_SLASHES.matcher("/" + trimSlashes(prefix) + "/" + trimSlashes(path)).replaceAll("/");
        return j.length() > 1 && j.endsWith("/") ? j.substring(0, j.length() - 1) : j;
    }

    private static String trimSlashes(String v) {
        int s = 0, e = v.length();
        while (s < e && v.charAt(s) == '/') s++;
        while (e > s && v.charAt(e - 1) == '/') e--;
        return v.substring(s, e);
    }

    // Spring META-INF/spring.components index generator
    private static final String COMPONENT_STEREOTYPE = "org.springframework.stereotype.Component";
    private static final Set<String> BUILTIN_COMPONENT_ANNOTATIONS = Set.of(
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
            "Lorg/springframework/boot/jackson/JsonComponent;"
    );

    public static void generateSpringComponentsIndex(List<String> inputPaths, String outputFile) throws IOException {
        Map<String, Set<String>> metaAnns = new ConcurrentHashMap<>();
        Map<String, Set<String>> candidates = new ConcurrentHashMap<>();
        ClassFile cf = ClassFile.of(
                ClassFile.DebugElementsOption.DROP_DEBUG,
                ClassFile.LineNumbersOption.DROP_LINE_NUMBERS,
                ClassFile.StackMapsOption.DROP_STACK_MAPS
        );

        try {
            inputPaths.parallelStream().map(File::new).filter(File::exists).forEach(f -> {
                try {
                    if (f.isDirectory()) {
                        try (var walk = Files.walk(f.toPath())) {
                            for (Path p : (Iterable<Path>) walk.filter(x -> x.toString().endsWith(".class"))::iterator) {
                                inspectSpringClass(cf.parse(p), metaAnns, candidates);
                            }
                        }
                    } else if (f.isFile() && f.getName().endsWith(".jar")) {
                        try (var jar = new JarFile(f)) {
                            var entries = jar.stream().filter(e -> !e.isDirectory() && e.getName().endsWith(".class")).toList();
                            for (var e : entries) {
                                try (var in = jar.getInputStream(e)) {
                                    inspectSpringClass(cf.parse(in.readAllBytes()), metaAnns, candidates);
                                }
                            }
                        }
                    }
                } catch (IOException ex) {
                    throw new UncheckedIOException(ex);
                }
            });
        } catch (UncheckedIOException ex) {
            throw ex.getCause();
        }

        Set<String> resolved = new HashSet<>(BUILTIN_COMPONENT_ANNOTATIONS);
        Map<String, Set<String>> reverse = new HashMap<>();
        for (var e : metaAnns.entrySet()) {
            for (var m : e.getValue()) reverse.computeIfAbsent(m, ignored -> new HashSet<>()).add(e.getKey());
        }
        Deque<String> q = new ArrayDeque<>(resolved);
        while (!q.isEmpty()) {
            var cur = q.removeFirst();
            var deps = reverse.get(cur);
            if (deps == null) continue;
            for (var d : deps) if (resolved.add(d)) q.addLast(d);
        }

        TreeSet<String> indexed = new TreeSet<>();
        for (var e : candidates.entrySet()) {
            for (var a : e.getValue()) {
                if (resolved.contains(a)) { indexed.add(e.getKey()); break; }
            }
        }

        Path out = Paths.get(outputFile);
        Files.createDirectories(out.getParent());
        StringBuilder sb = new StringBuilder(indexed.size() * 80);
        for (String fqcn : indexed) sb.append(fqcn).append('=').append(COMPONENT_STEREOTYPE).append('\n');
        Files.writeString(out, sb.toString(), StandardCharsets.UTF_8);
    }

    private static void inspectSpringClass(ClassModel model, Map<String, Set<String>> metaAnns, Map<String, Set<String>> candidates) {
        int flags = model.flags().flagsMask();
        if ((flags & (0x1000 | 0x8000)) != 0) return; // synthetic or module
        var attr = model.findAttribute(Attributes.runtimeVisibleAnnotations()).orElse(null);
        if (attr == null || attr.annotations().isEmpty()) return;
        Set<String> anns = new HashSet<>();
        for (var a : attr.annotations()) anns.add(a.classSymbol().descriptorString());
        String internalName = model.thisClass().asInternalName();
        if ((flags & 0x2000) != 0) metaAnns.put("L" + internalName + ";", anns);
        else if ((flags & (0x0200 | 0x4000)) == 0) candidates.put(internalName.replace('/', '.'), anns);
    }

    // Bytecode build conventions check (SecurityFilterChain @Order, @Value, controller auth)
    private static final String BEAN_DESC = "Lorg/springframework/context/annotation/Bean;";
    private static final String ORDER_DESC = "Lorg/springframework/core/annotation/Order;";
    private static final String VALUE_DESC = "Lorg/springframework/beans/factory/annotation/Value;";
    private static final String FILTER_CHAIN_RETURN = ")Lorg/springframework/security/web/SecurityFilterChain;";
    private static final String CONTROLLER_DESC = "Lorg/springframework/stereotype/Controller;";
    private static final String REST_CONTROLLER_DESC = "Lorg/springframework/web/bind/annotation/RestController;";
    private static final Set<String> AUTH_ANNS = Set.of(
            "Lorg/springframework/security/access/prepost/PreAuthorize;",
            "Lorg/springframework/security/access/prepost/PostAuthorize;",
            "Lorg/springframework/security/access/annotation/Secured;",
            "Ljakarta/annotation/security/RolesAllowed;",
            "Lno/reai/sec/PublicEndpoint;",
            "Lno/reai/sec/AuthenticatedUserEndpoint;",
            "Lno/reai/sec/CustomAuthorization;"
    );

    private record CtrlMethod(String className, String methodName, Set<String> classAnns, Set<String> methodAnns, List<String> routes) {}

    public static String verifyBytecodeConventions(List<String> jarPaths, boolean requireAuth) throws IOException {
        Map<Integer, List<String>> chainsByOrder = new ConcurrentHashMap<>();
        Map<String, Set<String>> metaAnns = new ConcurrentHashMap<>();
        List<String> violations = Collections.synchronizedList(new ArrayList<>());
        List<CtrlMethod> ctrlMethods = Collections.synchronizedList(new ArrayList<>());

        ClassFile cf = ClassFile.of(
                ClassFile.DebugElementsOption.DROP_DEBUG,
                ClassFile.LineNumbersOption.DROP_LINE_NUMBERS,
                ClassFile.StackMapsOption.DROP_STACK_MAPS
        );

        try {
            jarPaths.parallelStream().map(File::new).filter(File::exists).forEach(f -> {
                try {
                    if (f.isFile() && f.getName().endsWith(".jar")) {
                        try (var jar = new JarFile(f)) {
                            var entries = jar.stream().filter(e -> !e.isDirectory() && e.getName().endsWith(".class")).toList();
                            for (var e : entries) {
                                try (var in = jar.getInputStream(e)) {
                                    inspectConventionClass(cf.parse(in.readAllBytes()), requireAuth, chainsByOrder, metaAnns, violations, ctrlMethods);
                                }
                            }
                        }
                    }
                } catch (IOException ex) {
                    throw new UncheckedIOException(ex);
                }
            });
        } catch (UncheckedIOException ex) {
            throw ex.getCause();
        }

        // Duplicate SecurityFilterChain @Order check
        for (var e : new TreeMap<>(chainsByOrder).entrySet()) {
            if (e.getValue().size() > 1) {
                var sorted = new ArrayList<>(e.getValue());
                Collections.sort(sorted);
                violations.add("[security-filter-chain-order] duplicate @Order(" + e.getKey() + "): " + String.join(", ", sorted));
            }
        }

        // Resolve transitive meta-annotated authorization annotations
        if (requireAuth && !ctrlMethods.isEmpty()) {
            Set<String> resolvedAuth = new HashSet<>(AUTH_ANNS);
            Map<String, Set<String>> rev = new HashMap<>();
            for (var e : metaAnns.entrySet()) {
                for (var m : e.getValue()) rev.computeIfAbsent(m, ignored -> new HashSet<>()).add(e.getKey());
            }
            Deque<String> q = new ArrayDeque<>(resolvedAuth);
            while (!q.isEmpty()) {
                var cur = q.removeFirst();
                var deps = rev.get(cur);
                if (deps == null) continue;
                for (var d : deps) if (resolvedAuth.add(d)) q.addLast(d);
            }
            for (var cm : ctrlMethods) {
                boolean isWebAppController = cm.className().startsWith("no.reai.wa.") || cm.className().startsWith("no.reai.aw.");
                if (isWebAppController) {
                    for (String route : cm.routes()) {
                        if (route.equals("/api") || route.startsWith("/api/")) {
                            violations.add("[no-web-app-api-route] " + cm.className() + "." + cm.methodName()
                                    + " (" + route + "): web-app/admin-web controllers must not map /api routes");
                        }
                    }
                }
                boolean hasAuth = false;
                for (var a : cm.classAnns()) if (resolvedAuth.contains(a)) { hasAuth = true; break; }
                if (!hasAuth) {
                    for (var a : cm.methodAnns()) if (resolvedAuth.contains(a)) { hasAuth = true; break; }
                }
                if (!hasAuth) {
                    violations.add("[controller-authorization] " + cm.className() + "." + cm.methodName() + " is missing authorization annotation");
                }
            }
        }

        if (violations.isEmpty()) return null;
        Collections.sort(violations);
        return "Build convention violations (" + violations.size() + "):\n  - " + String.join("\n  - ", violations);
    }

    private static void inspectConventionClass(
            ClassModel model,
            boolean requireAuth,
            Map<Integer, List<String>> chainsByOrder,
            Map<String, Set<String>> metaAnns,
            List<String> violations,
            List<CtrlMethod> ctrlMethods
    ) {
        String className = model.thisClass().asInternalName().replace('/', '.');
        for (var method : model.methods()) {
            if (!method.methodTypeSymbol().descriptorString().endsWith(FILTER_CHAIN_RETURN)) continue;
            var rva = method.findAttribute(Attributes.runtimeVisibleAnnotations()).orElse(null);
            if (rva == null) continue;
            boolean isBean = false;
            Integer order = null;
            for (var ann : rva.annotations()) {
                String desc = ann.classSymbol().descriptorString();
                if (BEAN_DESC.equals(desc)) isBean = true;
                else if (ORDER_DESC.equals(desc)) {
                    for (var el : ann.elements()) {
                        if ("value".equals(el.name().stringValue()) && el.value() instanceof AnnotationValue.OfInt iv) {
                            order = iv.intValue();
                        }
                    }
                }
            }
            if (!isBean) continue;
            String beanName = className + "." + method.methodName().stringValue();
            if (order == null) violations.add("[security-filter-chain-order] " + beanName + " is missing @Order");
            else chainsByOrder.computeIfAbsent(order, ignored -> Collections.synchronizedList(new ArrayList<>())).add(beanName);
        }

        for (var field : model.fields()) {
            if ((field.flags().flagsMask() & ClassFile.ACC_FINAL) == 0) continue;
            var rva = field.findAttribute(Attributes.runtimeVisibleAnnotations()).orElse(null);
            if (rva == null) continue;
            for (var ann : rva.annotations()) {
                if (VALUE_DESC.equals(ann.classSymbol().descriptorString())) {
                    violations.add("[no-plain-value-property] " + className + "." + field.fieldName().stringValue()
                            + ": @Value targets final backing field; use @param:Value");
                }
            }
        }

        if (!requireAuth) return;
        var classRva = model.findAttribute(Attributes.runtimeVisibleAnnotations()).orElse(null);
        if (classRva == null) return;
        Set<String> classAnns = new HashSet<>();
        for (var a : classRva.annotations()) classAnns.add(a.classSymbol().descriptorString());
        if ((model.flags().flagsMask() & ClassFile.ACC_ANNOTATION) != 0) {
            metaAnns.put("L" + model.thisClass().asInternalName() + ";", classAnns);
        }
        if (!classAnns.contains(CONTROLLER_DESC) && !classAnns.contains(REST_CONTROLLER_DESC)) return;

        List<String> classPrefixes = classPrefixes(model);
        for (var mm : model.methods()) {
            var mRva = mm.findAttribute(Attributes.runtimeVisibleAnnotations()).orElse(null);
            if (mRva == null) continue;
            boolean isMapping = false;
            Set<String> mAnns = new HashSet<>();
            List<String> methodRoutes = new ArrayList<>();
            for (var a : mRva.annotations()) {
                String d = a.classSymbol().descriptorString();
                mAnns.add(d);
                if (MAPPING_ANNOTATIONS.containsKey(d)) {
                    isMapping = true;
                    for (String cp : classPrefixes) {
                        for (String mp : paths(a)) {
                            methodRoutes.add(combine(cp, mp));
                        }
                    }
                }
            }
            if (isMapping) {
                ctrlMethods.add(new CtrlMethod(className, mm.methodName().stringValue(), classAnns, mAnns, methodRoutes));
            }
        }
    }

    // Unused module dependency verifier (bytecode + resource + source hybrid)
    private static final Pattern INTERNAL_DESC_PAT = Pattern.compile("L([a-zA-Z0-9_/$]+);");
    private static final Pattern PACKAGE_PAT = Pattern.compile("(?m)^\\s*package\\s+([a-zA-Z0-9_.]+)");
    private static final Pattern IMPORT_PAT = Pattern.compile("(?m)^\\s*import\\s+([a-zA-Z0-9_.*]+)");
    private static final Pattern TOP_DECL_PAT = Pattern.compile(
            "(?m)^(?:public\\s+|internal\\s+)?(?:const\\s+val|val|var|fun|inline\\s+fun|typealias|class|interface|object|enum\\s+class|data\\s+class|sealed\\s+class|sealed\\s+interface|value\\s+class|annotation\\s+class)\\s+(?:<[^>]+>\\s+)?(?:[A-Za-z0-9_.<>?]+\\.)?([A-Za-z_][A-Za-z0-9_]*)");
    private static final String SPRING_BOOT_APP_DESC = "Lorg/springframework/boot/autoconfigure/SpringBootApplication;";

    private record ModDepInfo(
            String id,
            Path dir,
            List<String> projectDeps,
            Set<String> apiDeps,
            boolean isSpringBoot,
            boolean hasExternalApi,
            Set<String> ownedClasses,
            Set<String> ownedPackages,
            Set<String> referencedClasses,
            Set<String> resourceTexts
    ) {}

    private record TargetSyms(Set<String> packages, Set<String> symbols) {}

    /**
     * Each spec is tab-separated:
     * id \t modDir \t jarPath \t isSpringBoot \t hasExternalApi \t commaProjDeps \t commaApiDeps
     */
    public static String verifyModuleDependencies(List<String> specs) throws IOException {
        ClassFile cf = ClassFile.of(
                ClassFile.DebugElementsOption.DROP_DEBUG,
                ClassFile.LineNumbersOption.DROP_LINE_NUMBERS,
                ClassFile.StackMapsOption.DROP_STACK_MAPS
        );

        Map<String, ModDepInfo> modules = new LinkedHashMap<>();
        Map<String, String> classToOwner = new ConcurrentHashMap<>();

        List<ModDepInfo> parsed = specs.parallelStream().map(spec -> {
            String[] p = spec.split("\t", -1);
            String id = p[0];
            Path dir = Paths.get(p[1]);
            String jarPath = p[2];
            boolean isBoot = "true".equalsIgnoreCase(p[3]);
            boolean hasExtApi = "true".equalsIgnoreCase(p[4]);
            List<String> projDeps = p[5].isEmpty() ? List.of() : Arrays.asList(p[5].split(","));
            Set<String> apiDeps = p[6].isEmpty() ? Set.of() : new HashSet<>(Arrays.asList(p[6].split(",")));

            Set<String> ownedClasses = new HashSet<>();
            Set<String> ownedPackages = new HashSet<>();
            Set<String> refClasses = new HashSet<>();

            if (!jarPath.isEmpty()) {
                File jf = new File(jarPath);
                if (jf.isFile()) {
                    try (var jar = new JarFile(jf)) {
                        var entries = jar.stream().filter(e -> !e.isDirectory() && e.getName().endsWith(".class")).toList();
                        for (var e : entries) {
                            try (var in = jar.getInputStream(e)) {
                                ClassModel cm = cf.parse(in.readAllBytes());
                                String thisName = cm.thisClass().asInternalName();
                                ownedClasses.add(thisName);
                                int slash = thisName.lastIndexOf('/');
                                if (slash > 0) ownedPackages.add(thisName.substring(0, slash).replace('/', '.'));
                                classToOwner.put(thisName, id);

                                var rva = cm.findAttribute(Attributes.runtimeVisibleAnnotations()).orElse(null);
                                if (rva != null) {
                                    for (var ann : rva.annotations()) {
                                        if (SPRING_BOOT_APP_DESC.equals(ann.classSymbol().descriptorString())) {
                                            isBoot = true;
                                        }
                                    }
                                }
                                ConstantPool cp = cm.constantPool();
                                for (PoolEntry entry : cp) {
                                    if (entry instanceof ClassEntry ce) {
                                        String cn = ce.asInternalName();
                                        if (cn.startsWith("[")) {
                                            var m = INTERNAL_DESC_PAT.matcher(cn);
                                            while (m.find()) refClasses.add(m.group(1));
                                        } else {
                                            refClasses.add(cn);
                                        }
                                    } else if (entry instanceof Utf8Entry ue) {
                                        String s = ue.stringValue();
                                        if (s.indexOf('L') >= 0 && s.indexOf(';') >= 0 && s.indexOf('/') >= 0) {
                                            var m = INTERNAL_DESC_PAT.matcher(s);
                                            while (m.find()) refClasses.add(m.group(1));
                                        }
                                    }
                                }
                            }
                        }
                    } catch (IOException ex) {
                        throw new UncheckedIOException(ex);
                    }
                }
            }

            Set<String> resTexts = new HashSet<>();
            Path resDir = dir.resolve("src/main/resources");
            if (Files.isDirectory(resDir)) {
                try (var walk = Files.walk(resDir)) {
                    for (Path rf : walk.filter(Files::isRegularFile).toList()) {
                        String rel = resDir.relativize(rf).toString().replace('\\', '/');
                        if (rel.endsWith(".html") || rel.endsWith(".thim") || rel.endsWith(".properties")
                                || rel.endsWith(".yml") || rel.endsWith(".yaml") || rel.endsWith(".xml")
                                || rel.startsWith("META-INF/")) {
                            try { resTexts.add(Files.readString(rf, StandardCharsets.UTF_8)); } catch (IOException ignored) {}
                        }
                    }
                } catch (IOException ignored) {}
            }

            return new ModDepInfo(id, dir, projDeps, apiDeps, isBoot, hasExtApi, ownedClasses, ownedPackages, refClasses, resTexts);
        }).toList();

        for (var m : parsed) modules.put(m.id(), m);

        // Transitive api_deps closure
        Map<String, Set<String>> apiExports = new HashMap<>();
        for (var mod : modules.values()) {
            Set<String> visited = new HashSet<>();
            Deque<String> q = new ArrayDeque<>(mod.apiDeps());
            while (!q.isEmpty()) {
                String cur = q.poll();
                if (!visited.add(cur)) continue;
                var m2 = modules.get(cur);
                if (m2 != null) q.addAll(m2.apiDeps());
            }
            apiExports.put(mod.id(), visited);
        }

        Map<String, TargetSyms> symsCache = new ConcurrentHashMap<>();
        List<String> violations = new ArrayList<>();

        for (var mod : modules.values()) {
            Set<String> directlyRef = new HashSet<>();
            for (String rc : mod.referencedClasses()) {
                String owner = classToOwner.get(rc);
                if (owner != null && !owner.equals(mod.id())) directlyRef.add(owner);
            }

            for (String target : mod.projectDeps()) {
                if (directlyRef.contains(target)) continue;
                var targetMod = modules.get(target);
                if (targetMod == null) continue;

                boolean usedViaApi = targetMod.hasExternalApi();
                if (!usedViaApi) {
                    for (String exp : apiExports.getOrDefault(target, Set.of())) {
                        if (directlyRef.contains(exp)) { usedViaApi = true; break; }
                    }
                }
                if (usedViaApi) continue;

                if (isReferencedInResources(mod.resourceTexts(), targetMod.ownedClasses())) continue;
                if ("logging".equals(target) || "db".equals(target)) continue;

                TargetSyms syms = symsCache.computeIfAbsent(target, ignored -> collectTargetSyms(targetMod));
                if (isReferencedInSources(mod.dir(), syms)) continue;

                // An application needs modules it never refers to, such as jobs, but only when it runs.
                violations.add("[unused-module-dependency] " + mod.id() + "/smie.toml declares unused dependency :" + target
                        + (mod.isSpringBoot() ? ". Move it to runtime_only if the application needs it when it runs" : ""));
            }
        }

        if (violations.isEmpty()) return null;
        Collections.sort(violations);
        return "Unused module dependency violations (" + violations.size() + "):\n  - " + String.join("\n  - ", violations);
    }

    private static TargetSyms collectTargetSyms(ModDepInfo target) {
        Set<String> pkgs = new HashSet<>(target.ownedPackages());
        Set<String> syms = new HashSet<>();
        Path src = target.dir().resolve("src/main");
        if (Files.isDirectory(src)) {
            try (var walk = Files.walk(src)) {
                for (Path sf : walk.filter(p -> p.toString().endsWith(".kt") || p.toString().endsWith(".java")).toList()) {
                    String txt = Files.readString(sf, StandardCharsets.UTF_8);
                    var pm = PACKAGE_PAT.matcher(txt);
                    if (pm.find()) pkgs.add(pm.group(1));
                    var dm = TOP_DECL_PAT.matcher(txt);
                    while (dm.find()) {
                        String sym = dm.group(1);
                        if (sym.length() >= 3) syms.add(sym);
                    }
                }
            } catch (IOException ignored) {}
        }
        return new TargetSyms(pkgs, syms);
    }

    private static boolean isReferencedInResources(Set<String> resTexts, Set<String> targetOwnedClasses) {
        if (resTexts.isEmpty() || targetOwnedClasses.isEmpty()) return false;
        for (String resText : resTexts) {
            for (String cls : targetOwnedClasses) {
                if (resText.contains(cls.replace('/', '.'))) return true;
            }
        }
        return false;
    }

    private static boolean isReferencedInSources(Path consumerDir, TargetSyms target) {
        if (target.packages().isEmpty()) return false;
        for (String sub : List.of("src/main", "src/test")) {
            Path consumerSrc = consumerDir.resolve(sub);
            if (!Files.isDirectory(consumerSrc)) continue;
            try (var walk = Files.walk(consumerSrc)) {
                for (Path sf : walk.filter(p -> p.toString().endsWith(".kt") || p.toString().endsWith(".java")).toList()) {
                    String txt = Files.readString(sf, StandardCharsets.UTF_8);
                    String consumerPkg = "";
                    var pm = PACKAGE_PAT.matcher(txt);
                    if (pm.find()) consumerPkg = pm.group(1);
                    var im = IMPORT_PAT.matcher(txt);
                    while (im.find()) {
                        String imp = im.group(1);
                        for (String tp : target.packages()) {
                            if (imp.equals(tp + ".*") || (imp.startsWith(tp + ".") && imp.indexOf('.', tp.length() + 1) < 0)) {
                                String sym = imp.substring(tp.length() + 1);
                                if ("*".equals(sym) || target.symbols().contains(sym)) return true;
                            }
                        }
                    }
                    if (target.packages().contains(consumerPkg)) {
                        for (String sym : target.symbols()) {
                            if (Pattern.compile("\\b" + Pattern.quote(sym) + "\\b").matcher(txt).find()) return true;
                        }
                    }
                    for (String tp : target.packages()) {
                        if (!tp.equals(consumerPkg) && txt.contains(tp + ".")) {
                            for (String sym : target.symbols()) {
                                if (txt.contains(tp + "." + sym)) return true;
                            }
                        }
                    }
                }
            } catch (IOException ignored) {}
        }
        return false;
    }
}
