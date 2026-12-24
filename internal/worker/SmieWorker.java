import javax.tools.*;
import java.io.*;
import java.lang.reflect.Method;
import java.lang.reflect.Proxy;
import java.net.StandardProtocolFamily;
import java.net.UnixDomainSocketAddress;
import java.net.URL;
import java.net.URLClassLoader;
import java.nio.channels.Channels;
import java.nio.channels.ServerSocketChannel;
import java.nio.channels.SocketChannel;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.util.*;
import java.util.concurrent.*;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;

public class SmieWorker {
    private static URL[] compilerURLs;
    private static URLClassLoader sharedCL;
    private static final long START_TIME_MS = System.currentTimeMillis();
    private static final AtomicLong TOTAL_REQUESTS = new AtomicLong();
    private static final AtomicInteger ACTIVE = new AtomicInteger();
    private static final ConcurrentHashMap<String, URLClassLoader> TOOL_CLASSLOADERS = new ConcurrentHashMap<>();
    private static final ConcurrentHashMap<String, KspSlotPool> KSP_POOLS = new ConcurrentHashMap<>();

    private static final class KspSlotPool {
        private final URL[] urls;
        private final int maxSlots;
        private final ArrayBlockingQueue<URLClassLoader> available;
        private int created;

        KspSlotPool(URL[] urls, int maxSlots) {
            this.urls = urls;
            this.maxSlots = maxSlots;
            this.available = new ArrayBlockingQueue<>(maxSlots);
        }

        URLClassLoader acquire() throws InterruptedException {
            URLClassLoader cl = available.poll();
            if (cl != null) return cl;
            synchronized (this) {
                if (created < maxSlots) {
                    created++;
                    return new URLClassLoader(urls, ClassLoader.getPlatformClassLoader());
                }
            }
            return available.take();
        }

        void release(URLClassLoader cl) {
            available.offer(cl);
        }
    }

    public static void main(String[] args) throws Exception {
        String cpProp = System.getProperty("smie.compiler.cp", "");
        if (!cpProp.isEmpty()) {
            compilerURLs = pathsToUrls(Arrays.asList(cpProp.split(File.pathSeparator)));
        }

        // One compilation per core, whichever worktrees they come from.
        int threads = Math.max(2, Runtime.getRuntime().availableProcessors());
        String jobsProp = System.getProperty("smie.jobs");
        if (jobsProp != null && !jobsProp.isEmpty()) {
            threads = Math.max(1, Integer.parseInt(jobsProp));
        }

        ExecutorService pool = Executors.newFixedThreadPool(threads);
        sharedCL = compilerURLs != null && compilerURLs.length > 0
                ? new URLClassLoader(compilerURLs, ClassLoader.getPlatformClassLoader())
                : null;
        ThreadLocal<CompilerSlot> slotLocal = ThreadLocal.withInitial(() -> {
            try {
                return new CompilerSlot(sharedCL);
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        });

        String socketPath = System.getProperty("smie.socket", "");
        if (!socketPath.isEmpty()) {
            serveUnixSocket(socketPath, pool, slotLocal);
            System.exit(0);
        }
        BufferedReader reader = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        handleStream(reader, System.out, pool, slotLocal);
        System.exit(0); // the Kotlin compiler leaves threads behind that would keep this process alive
    }

    private static void serveUnixSocket(String socketPath, ExecutorService pool, ThreadLocal<CompilerSlot> slotLocal) throws Exception {
        Path sock = Paths.get(socketPath);
        Files.createDirectories(sock.getParent());
        Files.deleteIfExists(sock);
        long idleMs = Long.parseLong(System.getProperty("smie.idle.ms", "900000"));
        AtomicLong lastActive = new AtomicLong(System.currentTimeMillis());
        AtomicInteger connections = new AtomicInteger();

        try (ServerSocketChannel server = ServerSocketChannel.open(StandardProtocolFamily.UNIX)) {
            server.bind(UnixDomainSocketAddress.of(sock));
            Thread watchdog = new Thread(() -> {
                while (true) {
                    try {
                        Thread.sleep(15000);
                    } catch (InterruptedException e) {
                        return;
                    }
                    if (connections.get() == 0 && System.currentTimeMillis() - lastActive.get() > idleMs) {
                        try {
                            Files.deleteIfExists(sock);
                            server.close();
                        } catch (Exception ignored) {
                        }
                        System.exit(0);
                    }
                }
            }, "smie-idle-watchdog");
            watchdog.setDaemon(true);
            watchdog.start();

            while (true) {
                SocketChannel client;
                try {
                    client = server.accept();
                } catch (Exception e) {
                    break;
                }
                connections.incrementAndGet();
                Thread.ofVirtual().name("smie-conn").start(() -> {
                    try (SocketChannel c = client) {
                        BufferedReader r = new BufferedReader(new InputStreamReader(Channels.newInputStream(c), StandardCharsets.UTF_8));
                        PrintStream out = new PrintStream(Channels.newOutputStream(c), true, StandardCharsets.UTF_8);
                        handleStream(r, out, pool, slotLocal);
                    } catch (Exception ignored) {
                    } finally {
                        lastActive.set(System.currentTimeMillis());
                        connections.decrementAndGet();
                    }
                });
            }
        } finally {
            Files.deleteIfExists(sock);
        }
    }

    private static void handleStream(BufferedReader reader, PrintStream out, ExecutorService pool, ThreadLocal<CompilerSlot> slotLocal) throws IOException {
        final Object outLock = new Object();
        List<Future<?>> futures = new ArrayList<>();
        String line;
        while ((line = reader.readLine()) != null) {
            line = line.trim();
            if (line.isEmpty()) continue;
            if (line.equals("{\"op\":\"shutdown\"}")) {
                break;
            }
            if (line.equals("{\"op\":\"kill\"}")) {
                System.exit(0);
            }
            if (line.equals("{\"op\":\"status\"}")) {
                Runtime rt = Runtime.getRuntime();
                synchronized (outLock) {
                    out.println(String.format("{\"pid\":%d,\"uptime_ms\":%d,\"requests\":%d,\"active\":%d,\"heap_used_mb\":%d,\"heap_max_mb\":%d}",
                            ProcessHandle.current().pid(), System.currentTimeMillis() - START_TIME_MS, TOTAL_REQUESTS.get(), ACTIVE.get(),
                            (rt.totalMemory() - rt.freeMemory()) >> 20, rt.maxMemory() >> 20));
                }
                continue;
            }
            final String reqLine = line;
            futures.add(pool.submit(() -> {
                String id = "";
                TOTAL_REQUESTS.incrementAndGet();
                ACTIVE.incrementAndGet();
                try {
                    Map<String, Object> req = parseJsonObject(reqLine);
                    id = asString(req.get("id"));
                    String op = asString(req.get("op"));
                    if (op.isEmpty()) op = "compile";

                    List<Diag> diags = new ArrayList<>();
                    boolean ok;
                    String err = null;
                    String dataJson = null;

                    switch (op) {
                        case "compile" -> ok = handleCompile(req, slotLocal, diags);
                        case "snapshot" -> {
                            incremental().snapshot(asString(req.get("input")), asString(req.get("output")), "true".equals(asString(req.get("members"))));
                            ok = true;
                        }
                        case "ksp" -> ok = handleKsp(req, diags);
                        case "vev" -> ok = handleVev(req, diags);
                        case "thim_routes" -> {
                            SmieBytecodeTools.extractThimRoutes(asStringList(req.get("inputs")), asString(req.get("output")));
                            ok = true;
                        }
                        case "spring_index" -> {
                            SmieBytecodeTools.generateSpringComponentsIndex(asStringList(req.get("inputs")), asString(req.get("output")));
                            ok = true;
                        }
                        case "vev_verify_usage" -> {
                            err = SmieBytecodeTools.verifyVevQueryUsage(
                                    asStringList(req.get("inputs")),
                                    asString(req.get("queries_dir")),
                                    asString(req.get("package_name")),
                                    asString(req.get("class_name")),
                                    asString(req.get("project_dir"))
                            );
                            ok = err == null;
                        }
                        case "verify_conventions" -> {
                            boolean reqAuth = "true".equalsIgnoreCase(asString(req.get("require_auth")));
                            err = SmieBytecodeTools.verifyBytecodeConventions(asStringList(req.get("inputs")), reqAuth);
                            ok = err == null;
                        }
                        case "verify_module_deps" -> {
                            err = SmieBytecodeTools.verifyModuleDependencies(asStringList(req.get("specs")));
                            ok = err == null;
                        }
                        case "verify_call_graph" -> {
                            err = SmieCallGraphVerifier.verify(
                                    asStringList(req.get("inputs")),
                                    asStringList(req.get("prefixes")),
                                    asStringList(req.get("tenant_binders")),
                                    !"false".equalsIgnoreCase(asString(req.get("forbid_transactional"))),
                                    !"false".equalsIgnoreCase(asString(req.get("forbid_external_io")))
                            );
                            ok = err == null;
                        }
                        case "thim_message_usage" -> {
                            err = SmieThimChecks.verifyMessageUsage(asStringList(req.get("inputs")));
                            ok = err == null;
                        }
                        case "thim_icon_usage" -> {
                            err = SmieThimChecks.verifyIconUsage(asStringList(req.get("inputs")));
                            ok = err == null;
                        }
                        case "thim_css_usage" -> {
                            err = SmieThimChecks.verifyCssUsage(
                                    asString(req.get("root_dir")),
                                    asStringList(req.get("css_files")),
                                    asStringList(req.get("usage_files")),
                                    asStringList(req.get("module_specs"))
                            );
                            ok = err == null;
                        }
                        case "thim_id_references" -> {
                            err = SmieThimChecks.verifyIdReferences(
                                    asString(req.get("root_dir")),
                                    asStringList(req.get("usage_files")),
                                    asStringList(req.get("module_specs"))
                            );
                            ok = err == null;
                        }
                        case "analyze" -> {
                            dataJson = SmieAnalyzer.analyze(req);
                            ok = true;
                        }
                        case "java_exec" -> ok = handleJavaExec(req, diags);
                        default -> {
                            ok = false;
                            err = "unknown worker op: " + op;
                        }
                    }

                    emitResponse(out, outLock, id, ok, diags, err, dataJson);
                } catch (Throwable t) {
                    Throwable cause = t;
                    if (cause instanceof java.lang.reflect.InvocationTargetException ite && ite.getCause() != null) {
                        cause = ite.getCause();
                    }
                    StringWriter sw = new StringWriter();
                    cause.printStackTrace(new PrintWriter(sw));
                    emitResponse(out, outLock, id, false, Collections.emptyList(), cause.getMessage() != null ? cause.getMessage() + "\n" + sw : sw.toString(), null);
                } finally {
                    ACTIVE.decrementAndGet();
                }
            }));
        }

        for (Future<?> f : futures) {
            try {
                f.get();
            } catch (Exception ignored) {
            }
        }
    }

    private static final class Incremental {
        static final SmieIncremental INSTANCE;

        static {
            try {
                INSTANCE = new SmieIncremental(sharedCL);
            } catch (Exception e) {
                throw new ExceptionInInitializerError(e);
            }
        }
    }

    private static SmieIncremental incremental() { return Incremental.INSTANCE; }

    private static List<String> kotlinArgs(List<String> classpath, List<String> extraArgs, String moduleName) {
        List<String> args = new ArrayList<>(List.of("-no-stdlib", "-no-reflect", "-jvm-target", "27"));
        if (!moduleName.isEmpty()) args.addAll(List.of("-module-name", moduleName));
        if (!classpath.isEmpty()) args.addAll(List.of("-classpath", String.join(File.pathSeparator, classpath)));
        args.addAll(extraArgs);
        // One thread per core writes the classes. They are the same whatever the number of threads.
        if (extraArgs.stream().noneMatch(a -> a.startsWith("-Xbackend-threads"))) args.add("-Xbackend-threads=0");
        return args;
    }

    private static boolean handleCompile(Map<String, Object> req, ThreadLocal<CompilerSlot> slotLocal, List<Diag> diags) throws Exception {
        List<String> ktFiles = asStringList(req.get("kt_files"));
        List<String> javaFiles = asStringList(req.get("java_files"));
        List<String> classpath = asStringList(req.get("classpath"));
        List<String> procClasspath = asStringList(req.get("processor_classpath"));
        List<String> ktArgs = asStringList(req.get("kotlin_args"));
        List<String> javaArgs = asStringList(req.get("javac_args"));
        String outDir = asString(req.get("out_dir"));
        String moduleName = asString(req.get("module_name"));

        Files.createDirectories(Paths.get(outDir));
        boolean ok = true;

        if (!ktFiles.isEmpty()) {
            String stateDir = asString(req.get("state_dir"));
            if (stateDir.isEmpty()) {
                List<String> args = kotlinArgs(classpath, ktArgs, moduleName);
                args.addAll(List.of("-d", outDir));
                args.addAll(ktFiles);
                args.addAll(javaFiles);
                ok = slotLocal.get().compileKotlin(args, diags);
            } else {
                List<String> sources = new ArrayList<>(ktFiles);
                sources.addAll(javaFiles);
                ok = incremental().compile(sources, kotlinArgs(classpath, ktArgs, moduleName),
                        asStringList(req.get("snapshots")), stateDir, asString(req.get("root_dir")), diags);
                classpath.addFirst(Paths.get(stateDir, "classes").toString());
            }
        }

        if (ok && !javaFiles.isEmpty()) {
            ok = compileJava(javaFiles, classpath, procClasspath, javaArgs, outDir, diags);
        }
        return ok;
    }

    private static boolean handleKsp(Map<String, Object> req, List<Diag> diags) throws Exception {
        List<String> kspRuntimeCp = asStringList(req.get("ksp_runtime_cp"));
        List<String> procCp = asStringList(req.get("processor_cp"));

        String poolKey = String.join(File.pathSeparator, kspRuntimeCp);
        KspSlotPool slotPool = KSP_POOLS.computeIfAbsent(poolKey, k -> {
            try {
                int slots = Math.max(2, Math.min(4, Runtime.getRuntime().availableProcessors() / 2));
                return new KspSlotPool(pathsToUrls(kspRuntimeCp), slots);
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        });

        URLClassLoader kspCL = slotPool.acquire();
        ClassLoader prevTCC = Thread.currentThread().getContextClassLoader();
        try {
            Thread.currentThread().setContextClassLoader(kspCL);

            Class<?> builderClass = kspCL.loadClass("com.google.devtools.ksp.processing.KSPJvmConfig$Builder");
            Object b = builderClass.getDeclaredConstructor().newInstance();

            builderClass.getMethod("setModuleName", String.class).invoke(b, asString(req.get("module_name")));
            builderClass.getMethod("setSourceRoots", List.class).invoke(b, toFileList(asStringList(req.get("source_roots"))));
            builderClass.getMethod("setJavaSourceRoots", List.class).invoke(b, toFileList(asStringList(req.get("java_source_roots"))));
            builderClass.getMethod("setLibraries", List.class).invoke(b, toFileList(asStringList(req.get("libraries"))));
            builderClass.getMethod("setProcessorOptions", Map.class).invoke(b, asStringMap(req.get("processor_options")));
            builderClass.getMethod("setProjectBaseDir", File.class).invoke(b, new File(asString(req.get("project_base_dir"))));
            builderClass.getMethod("setOutputBaseDir", File.class).invoke(b, new File(asString(req.get("output_base_dir"))));
            builderClass.getMethod("setCachesDir", File.class).invoke(b, new File(asString(req.get("caches_dir"))));
            builderClass.getMethod("setClassOutputDir", File.class).invoke(b, new File(asString(req.get("class_output_dir"))));
            builderClass.getMethod("setKotlinOutputDir", File.class).invoke(b, new File(asString(req.get("kotlin_output_dir"))));
            builderClass.getMethod("setJavaOutputDir", File.class).invoke(b, new File(asString(req.get("java_output_dir"))));
            builderClass.getMethod("setResourceOutputDir", File.class).invoke(b, new File(asString(req.get("resource_output_dir"))));
            builderClass.getMethod("setJdkHome", File.class).invoke(b, new File(asString(req.get("jdk_home"))));
            builderClass.getMethod("setJvmTarget", String.class).invoke(b, "27");
            builderClass.getMethod("setLanguageVersion", String.class).invoke(b, asString(req.get("language_version")));
            builderClass.getMethod("setApiVersion", String.class).invoke(b, asString(req.get("api_version")));

            Object kspConfig = builderClass.getMethod("build").invoke(b);

            URL[] procUrls = pathsToUrls(procCp);
            try (URLClassLoader procCL = new URLClassLoader(procUrls, kspCL)) {
                Class<?> providerIface = kspCL.loadClass("com.google.devtools.ksp.processing.SymbolProcessorProvider");
                List<Object> providers = new ArrayList<>();
                for (Object p : ServiceLoader.load(providerIface, procCL)) {
                    providers.add(p);
                }
                if (providers.isEmpty()) {
                    diags.add(new Diag("error", "", 0, 0, "No KSP SymbolProcessorProvider found in processor classpath: " + procCp));
                    return false;
                }

                Class<?> loggerIface = kspCL.loadClass("com.google.devtools.ksp.processing.KSPLogger");
                final boolean[] hasError = {false};
                Object logger = Proxy.newProxyInstance(kspCL, new Class<?>[]{loggerIface}, (proxy, method, mArgs) -> {
                    String name = method.getName();
                    if (name.equals("error") && mArgs != null && mArgs.length >= 1) {
                        String msg = String.valueOf(mArgs[0]);
                        // KSP2 2.3.x Analysis API emits a non-fatal syntax notice for Kotlin 2.5 unnamed local variables (`val _ = ...`)
                        if (msg.contains("UnnamedLocalVariables")) {
                            return null;
                        }
                        hasError[0] = true;
                        diags.add(new Diag("error", "", 0, 0, msg));
                    } else if (name.equals("exception") && mArgs != null && mArgs.length >= 1) {
                        hasError[0] = true;
                        Throwable th = (Throwable) mArgs[0];
                        diags.add(new Diag("error", "", 0, 0, th != null ? th.toString() : "KSP exception"));
                    } else if (name.equals("warn") && mArgs != null && mArgs.length >= 1) {
                        diags.add(new Diag("warning", "", 0, 0, String.valueOf(mArgs[0])));
                    }
                    return null;
                });

                Class<?> kspClass = kspCL.loadClass("com.google.devtools.ksp.impl.KotlinSymbolProcessing");
                Class<?> kspConfigClass = kspCL.loadClass("com.google.devtools.ksp.processing.KSPConfig");
                Object ksp = kspClass.getConstructor(kspConfigClass, List.class, loggerIface)
                        .newInstance(kspConfig, providers, logger);
                Object exitCode = kspClass.getMethod("execute").invoke(ksp);
                int code = (int) exitCode.getClass().getMethod("getCode").invoke(exitCode);
                return code == 0 && !hasError[0];
            }
        } finally {
            Thread.currentThread().setContextClassLoader(prevTCC);
            slotPool.release(kspCL);
        }
    }

    private static List<File> toFileList(List<String> paths) {
        List<File> out = new ArrayList<>(paths.size());
        for (String p : paths) {
            if (p != null && !p.isEmpty()) out.add(new File(p));
        }
        return out;
    }

    private static Map<String, String> asStringMap(Object o) {
        Map<String, String> out = new LinkedHashMap<>();
        if (o instanceof Map<?, ?> m) {
            for (var e : m.entrySet()) {
                out.put(String.valueOf(e.getKey()), e.getValue() == null ? "" : String.valueOf(e.getValue()));
            }
        }
        return out;
    }

    private static boolean handleVev(Map<String, Object> req, List<Diag> diags) throws Exception {
        List<String> vevCp = asStringList(req.get("vev_cp"));
        List<String> vevArgs = asStringList(req.get("args"));

        URLClassLoader vevCL = getOrCreateToolClassLoader("vev:" + String.join(File.pathSeparator, vevCp), vevCp);
        ClassLoader prevTCC = Thread.currentThread().getContextClassLoader();
        try {
            Thread.currentThread().setContextClassLoader(vevCL);
            Class<?> mainClass = vevCL.loadClass("no.beint.vev.compiler.Main");
            Method mainMethod = mainClass.getMethod("main", String[].class);
            mainMethod.invoke(null, (Object) vevArgs.toArray(new String[0]));
            return true;
        } catch (java.lang.reflect.InvocationTargetException ite) {
            Throwable c = ite.getCause() != null ? ite.getCause() : ite;
            diags.add(new Diag("error", "", 0, 0, c.getMessage() != null ? c.getMessage() : c.toString()));
            return false;
        } finally {
            Thread.currentThread().setContextClassLoader(prevTCC);
        }
    }

    private static boolean handleJavaExec(Map<String, Object> req, List<Diag> diags) throws Exception {
        List<String> cp = asStringList(req.get("classpath"));
        String mainClassName = asString(req.get("main_class"));
        List<String> execArgs = asStringList(req.get("args"));

        URLClassLoader toolCL = getOrCreateToolClassLoader("exec:" + String.join(File.pathSeparator, cp), cp);
        ClassLoader prevTCC = Thread.currentThread().getContextClassLoader();
        try {
            Thread.currentThread().setContextClassLoader(toolCL);
            Class<?> mainClass = toolCL.loadClass(mainClassName);
            Method mainMethod = mainClass.getMethod("main", String[].class);
            mainMethod.invoke(null, (Object) execArgs.toArray(new String[0]));
            return true;
        } catch (java.lang.reflect.InvocationTargetException ite) {
            Throwable c = ite.getCause() != null ? ite.getCause() : ite;
            diags.add(new Diag("error", "", 0, 0, c.getMessage() != null ? c.getMessage() : c.toString()));
            return false;
        } finally {
            Thread.currentThread().setContextClassLoader(prevTCC);
        }
    }

    private static URLClassLoader getOrCreateToolClassLoader(String key, List<String> cp) {
        return TOOL_CLASSLOADERS.computeIfAbsent(key, k -> {
            try {
                return new URLClassLoader(pathsToUrls(cp), ClassLoader.getPlatformClassLoader());
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        });
    }

    private static URL[] pathsToUrls(List<String> paths) throws Exception {
        List<URL> urls = new ArrayList<>(paths.size());
        for (String p : paths) {
            if (p != null && !p.isEmpty()) {
                urls.add(Paths.get(p).toUri().toURL());
            }
        }
        return urls.toArray(new URL[0]);
    }

    private static boolean compileJava(
            List<String> javaFiles,
            List<String> classpath,
            List<String> procClasspath,
            List<String> extraArgs,
            String outDir,
            List<Diag> diags
    ) {
        JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
        if (compiler == null) {
            diags.add(new Diag("error", "", 0, 0, "No system JavaCompiler available (JDK 27 required)"));
            return false;
        }
        DiagnosticCollector<JavaFileObject> collector = new DiagnosticCollector<>();
        try (StandardJavaFileManager fm = compiler.getStandardFileManager(collector, null, StandardCharsets.UTF_8)) {
            Iterable<? extends JavaFileObject> units = fm.getJavaFileObjectsFromStrings(javaFiles);
            List<String> opts = new ArrayList<>();
            opts.add("-d");
            opts.add(outDir);
            opts.add("--release");
            opts.add("27");
            opts.add("-g");
            List<String> fullCp = new ArrayList<>(classpath);
            fullCp.add(0, outDir);
            boolean isModular = false;
            for (String jf : javaFiles) {
                if (jf.endsWith("/module-info.java") || jf.endsWith("\\module-info.java") || jf.equals("module-info.java")) {
                    isModular = true;
                    break;
                }
            }
            if (isModular) {
                opts.add("--module-path");
                opts.add(String.join(File.pathSeparator, fullCp));
            } else {
                opts.add("-classpath");
                opts.add(String.join(File.pathSeparator, fullCp));
            }
            if (!procClasspath.isEmpty()) {
                opts.add("-processorpath");
                opts.add(String.join(File.pathSeparator, procClasspath));
            } else {
                opts.add("-proc:none");
            }
            opts.addAll(extraArgs);

            Boolean success = compiler.getTask(null, fm, collector, opts, null, units).call();
            for (Diagnostic<? extends JavaFileObject> d : collector.getDiagnostics()) {
                String sev = switch (d.getKind()) {
                    case ERROR -> "error";
                    case WARNING, MANDATORY_WARNING -> "warning";
                    default -> "info";
                };
                String file = d.getSource() != null ? d.getSource().getName() : "";
                diags.add(new Diag(sev, file, (int) d.getLineNumber(), (int) d.getColumnNumber(), d.getMessage(null)));
            }
            return Boolean.TRUE.equals(success);
        } catch (IOException e) {
            diags.add(new Diag("error", "", 0, 0, e.getMessage()));
            return false;
        }
    }

    static class CompilerSlot {
        private final URLClassLoader cl;
        private final Object compiler;
        private final Method execMethod;
        private final Method parseArgsMethod;
        private final Object servicesEmpty;
        private final Class<?> msgCollectorClass;
        private final Class<?> argsClass;

        CompilerSlot(URLClassLoader cl) throws Exception {
            this.cl = cl;
            Class<?> k2Class = cl.loadClass("org.jetbrains.kotlin.cli.jvm.K2JVMCompiler");
            this.compiler = k2Class.getDeclaredConstructor().newInstance();
            this.msgCollectorClass = cl.loadClass("org.jetbrains.kotlin.cli.common.messages.MessageCollector");
            Class<?> servicesClass = cl.loadClass("org.jetbrains.kotlin.config.Services");
            this.servicesEmpty = servicesClass.getField("EMPTY").get(null);
            this.argsClass = cl.loadClass("org.jetbrains.kotlin.cli.common.arguments.K2JVMCompilerArguments");

            Method foundExec = null;
            Method foundParse = null;
            for (Method m : k2Class.getMethods()) {
                if (m.getName().equals("exec") && m.getParameterCount() == 3 && m.getParameterTypes()[0].equals(msgCollectorClass)) {
                    foundExec = m;
                }
                if (m.getName().equals("parseArguments") && m.getParameterCount() == 2) {
                    foundParse = m;
                }
            }
            if (foundExec == null || foundParse == null) {
                throw new NoSuchMethodException("K2JVMCompiler exec/parseArguments not found");
            }
            this.execMethod = foundExec;
            this.parseArgsMethod = foundParse;
        }

        boolean compileKotlin(List<String> args, List<Diag> diags) throws Exception {
            Object k2Args = argsClass.getDeclaredConstructor().newInstance();
            parseArgsMethod.invoke(compiler, args.toArray(new String[0]), k2Args);

            final boolean[] hasError = {false};
            Object collector = Proxy.newProxyInstance(
                    cl,
                    new Class<?>[]{msgCollectorClass},
                    (proxy, method, mArgs) -> {
                        String mName = method.getName();
                        if (mName.equals("hasErrors")) return hasError[0];
                        if (mName.equals("clear")) {
                            hasError[0] = false;
                            return null;
                        }
                        if (mName.equals("report") && mArgs != null && mArgs.length >= 2) {
                            String sevStr = String.valueOf(mArgs[0]).toLowerCase();
                            if (sevStr.equals("error") || sevStr.equals("exception")) {
                                hasError[0] = true;
                                sevStr = "error";
                            } else if (sevStr.equals("strong_warning") || sevStr.equals("warning")) {
                                sevStr = "warning";
                            } else if (sevStr.equals("logging") || sevStr.equals("output")) {
                                return null;
                            }
                            String msg = String.valueOf(mArgs[1]);
                            String file = "";
                            int line = 0;
                            int col = 0;
                            if (mArgs.length >= 3 && mArgs[2] != null) {
                                Object loc = mArgs[2];
                                try {
                                    file = String.valueOf(loc.getClass().getMethod("getPath").invoke(loc));
                                    line = (int) loc.getClass().getMethod("getLine").invoke(loc);
                                    col = (int) loc.getClass().getMethod("getColumn").invoke(loc);
                                } catch (Exception ignored) {
                                }
                            }
                            diags.add(new Diag(sevStr, file, line, col, msg));
                            return null;
                        }
                        return null;
                    }
            );

            Object exitCode = execMethod.invoke(compiler, collector, servicesEmpty, k2Args);
            int code = (int) exitCode.getClass().getMethod("getCode").invoke(exitCode);
            return code == 0 && !hasError[0];
        }
    }

    static class Diag {
        final String severity, file, message;
        final int line, col;
        Diag(String severity, String file, int line, int col, String message) {
            this.severity = severity;
            this.file = file;
            this.line = line;
            this.col = col;
            this.message = message;
        }
    }

    private static void emitResponse(PrintStream out, Object lock, String id, boolean ok, List<Diag> diags, String error, String dataJson) {
        StringBuilder sb = new StringBuilder();
        sb.append("{\"id\":\"").append(esc(id)).append("\",\"ok\":").append(ok);
        if (error != null) {
            sb.append(",\"error\":\"").append(esc(error)).append("\"");
        }
        if (dataJson != null) {
            sb.append(",\"data\":").append(dataJson);
        }
        sb.append(",\"diagnostics\":[");
        for (int i = 0; i < diags.size(); i++) {
            Diag d = diags.get(i);
            if (i > 0) sb.append(',');
            sb.append("{\"severity\":\"").append(esc(d.severity)).append("\"");
            sb.append(",\"file\":\"").append(esc(d.file)).append("\"");
            sb.append(",\"line\":").append(d.line);
            sb.append(",\"col\":").append(d.col);
            sb.append(",\"message\":\"").append(esc(d.message)).append("\"}");
        }
        sb.append("]}");
        synchronized (lock) {
            out.println(sb.toString());
            out.flush();
        }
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

    private static Map<String, Object> parseJsonObject(String s) {
        int[] p = {0};
        return readObj(s, p);
    }

    private static void skipWs(String s, int[] p) {
        while (p[0] < s.length() && Character.isWhitespace(s.charAt(p[0]))) p[0]++;
    }

    private static Object readVal(String s, int[] p) {
        skipWs(s, p);
        if (p[0] >= s.length()) return null;
        char c = s.charAt(p[0]);
        if (c == '{') return readObj(s, p);
        if (c == '[') return readArr(s, p);
        if (c == '"') return readStr(s, p);
        int start = p[0];
        while (p[0] < s.length() && ",]}".indexOf(s.charAt(p[0])) < 0) p[0]++;
        return s.substring(start, p[0]).trim();
    }

    private static Map<String, Object> readObj(String s, int[] p) {
        Map<String, Object> m = new LinkedHashMap<>();
        skipWs(s, p);
        p[0]++;
        skipWs(s, p);
        if (p[0] < s.length() && s.charAt(p[0]) == '}') { p[0]++; return m; }
        while (p[0] < s.length()) {
            skipWs(s, p);
            String k = readStr(s, p);
            skipWs(s, p);
            p[0]++;
            Object v = readVal(s, p);
            m.put(k, v);
            skipWs(s, p);
            if (p[0] < s.length() && s.charAt(p[0]) == ',') { p[0]++; continue; }
            if (p[0] < s.length() && s.charAt(p[0]) == '}') { p[0]++; break; }
            break;
        }
        return m;
    }

    private static List<Object> readArr(String s, int[] p) {
        List<Object> list = new ArrayList<>();
        p[0]++;
        skipWs(s, p);
        if (p[0] < s.length() && s.charAt(p[0]) == ']') { p[0]++; return list; }
        while (p[0] < s.length()) {
            list.add(readVal(s, p));
            skipWs(s, p);
            if (p[0] < s.length() && s.charAt(p[0]) == ',') { p[0]++; continue; }
            if (p[0] < s.length() && s.charAt(p[0]) == ']') { p[0]++; break; }
            break;
        }
        return list;
    }

    private static String readStr(String s, int[] p) {
        skipWs(s, p);
        p[0]++;
        StringBuilder sb = new StringBuilder();
        while (p[0] < s.length()) {
            char c = s.charAt(p[0]++);
            if (c == '"') break;
            if (c == '\\' && p[0] < s.length()) {
                char e = s.charAt(p[0]++);
                switch (e) {
                    case '"' -> sb.append('"');
                    case '\\' -> sb.append('\\');
                    case 'n' -> sb.append('\n');
                    case 'r' -> sb.append('\r');
                    case 't' -> sb.append('\t');
                    case 'u' -> {
                        if (p[0] + 4 <= s.length()) {
                            sb.append((char) Integer.parseInt(s.substring(p[0], p[0] + 4), 16));
                            p[0] += 4;
                        }
                    }
                    default -> sb.append(e);
                }
            } else {
                sb.append(c);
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
