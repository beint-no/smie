import javax.tools.*;
import java.io.*;
import java.lang.reflect.Constructor;
import java.lang.reflect.Method;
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

public class SmieWorker {
    private static final Object STDOUT_LOCK = new Object();
    private static URL[] compilerURLs;

    public static void main(String[] args) throws Exception {
        String cpProp = System.getProperty("smie.compiler.cp", "");
        if (!cpProp.isEmpty()) {
            String[] parts = cpProp.split(File.pathSeparator);
            List<URL> urls = new ArrayList<>();
            for (String p : parts) {
                if (!p.isEmpty()) {
                    urls.add(Paths.get(p).toUri().toURL());
                }
            }
            compilerURLs = urls.toArray(new URL[0]);
        }

        int threads = Math.max(2, Math.min(8, Runtime.getRuntime().availableProcessors()));
        String jobsProp = System.getProperty("smie.jobs");
        if (jobsProp != null && !jobsProp.isEmpty()) {
            threads = Math.max(1, Integer.parseInt(jobsProp));
        }

        ExecutorService pool = Executors.newFixedThreadPool(threads);
        final URLClassLoader sharedCL = new URLClassLoader(compilerURLs, ClassLoader.getPlatformClassLoader());
        ThreadLocal<CompilerSlot> slotLocal = ThreadLocal.withInitial(() -> {
            try {
                return new CompilerSlot(sharedCL);
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        });

        BufferedReader reader = new BufferedReader(new InputStreamReader(System.in, StandardCharsets.UTF_8));
        String socketPath = System.getProperty("smie.socket", "");
        if (!socketPath.isEmpty()) {
            serveUnixSocket(socketPath, pool, slotLocal);
            pool.shutdown();
            return;
        }
        handleStream(reader, System.out, pool, slotLocal);
        pool.shutdown();
    }

    private static void serveUnixSocket(String socketPath, ExecutorService pool, ThreadLocal<CompilerSlot> slotLocal) throws Exception {
        Path sock = Paths.get(socketPath);
        Files.createDirectories(sock.getParent());
        Files.deleteIfExists(sock);
        long idleMs = Long.parseLong(System.getProperty("smie.idle.ms", "900000"));
        long[] lastActive = {System.currentTimeMillis()};

        try (ServerSocketChannel server = ServerSocketChannel.open(StandardProtocolFamily.UNIX)) {
            server.bind(UnixDomainSocketAddress.of(sock));
            // Idle watchdog thread
            Thread watchdog = new Thread(() -> {
                while (true) {
                    try {
                        Thread.sleep(15000);
                    } catch (InterruptedException e) {
                        return;
                    }
                    if (System.currentTimeMillis() - lastActive[0] > idleMs) {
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
                lastActive[0] = System.currentTimeMillis();
                Thread connThread = new Thread(() -> {
                    try (SocketChannel c = client) {
                        BufferedReader r = new BufferedReader(new InputStreamReader(Channels.newInputStream(c), StandardCharsets.UTF_8));
                        PrintStream out = new PrintStream(Channels.newOutputStream(c), true, StandardCharsets.UTF_8);
                        handleStream(r, out, pool, slotLocal);
                        lastActive[0] = System.currentTimeMillis();
                    } catch (Exception ignored) {
                    }
                }, "smie-conn");
                connThread.setDaemon(true);
                connThread.start();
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
            final String reqLine = line;
            futures.add(pool.submit(() -> {
                String id = "";
                try {
                    Map<String, Object> req = parseJsonObject(reqLine);
                    id = asString(req.get("id"));
                    List<String> ktFiles = asStringList(req.get("kt_files"));
                    List<String> javaFiles = asStringList(req.get("java_files"));
                    List<String> classpath = asStringList(req.get("classpath"));
                    List<String> ktArgs = asStringList(req.get("kotlin_args"));
                    List<String> javaArgs = asStringList(req.get("javac_args"));
                    String outDir = asString(req.get("out_dir"));
                    String jvmTarget = asString(req.get("jvm_target"));
                    String moduleName = asString(req.get("module_name"));

                    Files.createDirectories(Paths.get(outDir));
                    List<Diag> diags = new ArrayList<>();
                    boolean ok = true;

                    if (!ktFiles.isEmpty()) {
                        CompilerSlot slot = slotLocal.get();
                        ok = slot.compileKotlin(ktFiles, javaFiles, classpath, ktArgs, outDir, jvmTarget, moduleName, diags);
                    }

                    if (ok && !javaFiles.isEmpty()) {
                        ok = compileJava(javaFiles, classpath, javaArgs, outDir, jvmTarget, diags);
                    }

                    emitResponse(out, outLock, id, ok, diags, null);
                } catch (Throwable t) {
                    StringWriter sw = new StringWriter();
                    t.printStackTrace(new PrintWriter(sw));
                    emitResponse(out, outLock, id, false, Collections.emptyList(), sw.toString());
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

    private static boolean compileJava(
            List<String> javaFiles,
            List<String> classpath,
            List<String> extraArgs,
            String outDir,
            String jvmTarget,
            List<Diag> diags
    ) {
        JavaCompiler compiler = ToolProvider.getSystemJavaCompiler();
        if (compiler == null) {
            diags.add(new Diag("error", "", 0, 0, "No system JavaCompiler available (JDK required, not JRE)"));
            return false;
        }
        DiagnosticCollector<JavaFileObject> collector = new DiagnosticCollector<>();
        try (StandardJavaFileManager fm = compiler.getStandardFileManager(collector, null, StandardCharsets.UTF_8)) {
            Iterable<? extends JavaFileObject> units = fm.getJavaFileObjectsFromStrings(javaFiles);
            List<String> opts = new ArrayList<>();
            opts.add("-d");
            opts.add(outDir);
            if (!jvmTarget.isEmpty()) {
                opts.add("--release");
                opts.add(jvmTarget);
            }
            List<String> fullCp = new ArrayList<>(classpath);
            fullCp.add(0, outDir);
            opts.add("-classpath");
            opts.add(String.join(File.pathSeparator, fullCp));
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
        private final Object servicesEmpty;
        private final Class<?> msgCollectorClass;
        private final Class<?> severityClass;

        CompilerSlot(URLClassLoader cl) throws Exception {
            this.cl = cl;
            Class<?> k2Class = cl.loadClass("org.jetbrains.kotlin.cli.jvm.K2JVMCompiler");
            this.compiler = k2Class.getDeclaredConstructor().newInstance();
            this.msgCollectorClass = cl.loadClass("org.jetbrains.kotlin.cli.common.messages.MessageCollector");
            Class<?> servicesClass = cl.loadClass("org.jetbrains.kotlin.config.Services");
            this.servicesEmpty = servicesClass.getField("EMPTY").get(null);
            Class<?> argsClass = cl.loadClass("org.jetbrains.kotlin.cli.common.arguments.K2JVMCompilerArguments");
            this.severityClass = cl.loadClass("org.jetbrains.kotlin.cli.common.messages.CompilerMessageSeverity");
            Class<?> commonArgsClass = cl.loadClass("org.jetbrains.kotlin.cli.common.arguments.CommonToolArguments");
            Method foundExec = null;
            for (Method m : k2Class.getMethods()) {
                if (m.getName().equals("exec") && m.getParameterCount() == 3 && m.getParameterTypes()[0].equals(msgCollectorClass)) {
                    foundExec = m;
                    break;
                }
            }
            if (foundExec == null) {
                throw new NoSuchMethodException("K2JVMCompiler.exec(MessageCollector, Services, CommonToolArguments)");
            }
            this.execMethod = foundExec;
        }

        boolean compileKotlin(
                List<String> ktFiles,
                List<String> javaFiles,
                List<String> classpath,
                List<String> extraArgs,
                String outDir,
                String jvmTarget,
                String moduleName,
                List<Diag> diags
        ) throws Exception {
            List<String> args = new ArrayList<>();
            args.add("-d");
            args.add(outDir);
            args.add("-no-stdlib");
            args.add("-no-reflect");
            if (!jvmTarget.isEmpty()) {
                args.add("-jvm-target");
                args.add(jvmTarget);
            }
            if (!moduleName.isEmpty()) {
                args.add("-module-name");
                args.add(moduleName);
            }
            if (!classpath.isEmpty()) {
                args.add("-classpath");
                args.add(String.join(File.pathSeparator, classpath));
            }
            args.addAll(extraArgs);
            args.addAll(ktFiles);
            args.addAll(javaFiles); // kotlinc inspects .java files for Kotlin<->Java interop

            Class<?> argsClass = cl.loadClass("org.jetbrains.kotlin.cli.common.arguments.K2JVMCompilerArguments");
            Object k2Args = argsClass.getDeclaredConstructor().newInstance();
            Method parseArgs = null;
            for (Method m : compiler.getClass().getMethods()) {
                if (m.getName().equals("parseArguments") && m.getParameterCount() == 2) {
                    parseArgs = m;
                    break;
                }
            }
            parseArgs.invoke(compiler, args.toArray(new String[0]), k2Args);

            final boolean[] hasError = {false};
            Object collector = java.lang.reflect.Proxy.newProxyInstance(
                    cl,
                    new Class<?>[]{msgCollectorClass},
                    (proxy, method, mArgs) -> {
                        String mName = method.getName();
                        if (mName.equals("hasErrors")) {
                            return hasError[0];
                        }
                        if (mName.equals("clear")) {
                            hasError[0] = false;
                            return null;
                        }
                        if (mName.equals("report") && mArgs != null && mArgs.length >= 2) {
                            Object sev = mArgs[0];
                            String sevStr = sev.toString().toLowerCase();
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

    private static void emitResponse(PrintStream out, Object lock, String id, boolean ok, List<Diag> diags, String error) {
        StringBuilder sb = new StringBuilder();
        sb.append("{\"id\":\"").append(esc(id)).append("\",\"ok\":").append(ok);
        if (error != null) {
            sb.append(",\"error\":\"").append(esc(error)).append("\"");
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

    // Minimal recursive-descent JSON parser for worker requests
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
        p[0]++; // '{'
        skipWs(s, p);
        if (p[0] < s.length() && s.charAt(p[0]) == '}') { p[0]++; return m; }
        while (p[0] < s.length()) {
            skipWs(s, p);
            String k = readStr(s, p);
            skipWs(s, p);
            p[0]++; // ':'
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
        p[0]++; // '['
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
        p[0]++; // '"'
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
