import java.io.File;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.lang.reflect.Proxy;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.ArrayList;
import java.util.List;

/** Compiles Kotlin incrementally with the Build Tools API, the interface Gradle's Kotlin plugin uses too. */
final class SmieIncremental {
    private static final String API = "org.jetbrains.kotlin.buildtools.api.";
    private static final String REPORTED = "\u0000reported";

    private final ClassLoader loader;
    private final Object toolchains;
    private final Object jvm;

    SmieIncremental(ClassLoader loader) throws Exception {
        this.loader = loader;
        Class<?> type = loader.loadClass(API + "KotlinToolchains");
        this.toolchains = type.getMethod("loadImplementation", ClassLoader.class).invoke(null, loader);
        this.jvm = type.getMethod("getToolchain", Class.class).invoke(toolchains, loader.loadClass(API + "jvm.JvmPlatformToolchain"));
    }

    /** Writes the signatures of a class path entry, which later compilations compare to find what a changed JAR affects. */
    void snapshot(String jar, String output, boolean members) throws Exception {
        Object builder = call(jvm, "classpathSnapshottingOperationBuilder", Path.of(jar));
        Class<?> granularity = loader.loadClass(API + "jvm.ClassSnapshotGranularity");
        set(builder, "jvm.operations.JvmClasspathSnapshottingOperation", "GRANULARITY",
                granularity.getField(members ? "CLASS_MEMBER_LEVEL" : "CLASS_LEVEL").get(null));
        Object snapshot = execute(call(builder, "build"), null);
        loader.loadClass(API + "jvm.ClasspathEntrySnapshot").getMethod("saveSnapshot", File.class).invoke(snapshot, new File(output));
    }

    /** Compiles into state/classes, recompiling only what changed since the compilation that left state behind. */
    boolean compile(List<String> sources, List<String> args, List<String> snapshots, String state, String root,
                    List<SmieWorker.Diag> diags) throws Exception {
        Path stateDir = Path.of(state);
        Path classes = Files.createDirectories(stateDir.resolve("classes"));
        Path caches = Files.createDirectories(stateDir.resolve("caches"));

        Object builder = call(jvm, "jvmCompilationOperationBuilder", paths(sources), classes);
        call(call(builder, "getCompilerArguments"), "applyArgumentStrings", args);

        Object unknown = loader.loadClass(API + "SourcesChanges$ToBeCalculated").getField("INSTANCE").get(null);
        Object config = call(builder, "snapshotBasedIcConfigurationBuilder", caches, unknown, paths(snapshots));
        String base = "BaseIncrementalCompilationConfiguration";
        set(config, base, "ROOT_PROJECT_DIR", Path.of(root));
        set(config, base, "MODULE_BUILD_DIR", stateDir);
        set(config, base, "BACKUP_CLASSES", true);
        set(config, base, "KEEP_IC_CACHES_IN_MEMORY", true);
        set(config, base, "TRACK_CONFIGURATION_INPUTS", false); // it would count the paths of JARs; Smie compares the settings itself
        set(config, "jvm.JvmSnapshotBasedIncrementalCompilationConfiguration", "PRECISE_JAVA_TRACKING", true);
        set(builder, "jvm.operations.JvmCompilationOperation", "INCREMENTAL_COMPILATION", call(config, "build"));

        Class<?> rendererType = loader.loadClass(API + "CompilerMessageRenderer");
        set(builder, "BaseCompilationOperation", "COMPILER_MESSAGE_RENDERER",
                Proxy.newProxyInstance(loader, new Class<?>[]{rendererType}, (proxy, method, a) -> {
                    if (!method.getName().equals("render")) return objectMethod(proxy, method, a);
                    String severity = String.valueOf(a[0]).toLowerCase();
                    severity = severity.contains("error") || severity.contains("exception") ? "error"
                            : severity.contains("warning") ? "warning" : "info";
                    String file = "";
                    int line = 0, column = 0;
                    if (a[2] != null) {
                        file = String.valueOf(call(a[2], "getPath"));
                        line = (int) call(a[2], "getLine");
                        column = (int) call(a[2], "getColumn");
                    }
                    if (!severity.equals("info")) {
                        synchronized (diags) {
                            diags.add(new SmieWorker.Diag(severity, file, line, column, String.valueOf(a[1])));
                        }
                    }
                    return REPORTED;
                }));

        String result = String.valueOf(execute(call(builder, "build"), diags));
        if (!result.equals("COMPILATION_SUCCESS") && diags.stream().noneMatch(d -> d.severity.equals("error"))) {
            diags.add(new SmieWorker.Diag("error", "", 0, 0, "Kotlin compiler: " + result));
        }
        return result.equals("COMPILATION_SUCCESS");
    }

    private Object execute(Object operation, List<SmieWorker.Diag> diags) throws Exception {
        Class<?> loggerType = loader.loadClass(API + "KotlinLogger");
        Object logger = Proxy.newProxyInstance(loader, new Class<?>[]{loggerType}, (proxy, method, a) -> {
            switch (method.getName()) {
                case "isDebugEnabled" -> {
                    return false;
                }
                case "error" -> {
                    String message = String.valueOf(a[0]);
                    if (diags != null && !message.contains(REPORTED)) {
                        synchronized (diags) {
                            diags.add(new SmieWorker.Diag("error", "", 0, 0, a.length > 1 && a[1] != null ? message + ": " + a[1] : message));
                        }
                    }
                    return null;
                }
                case "warn", "info", "debug", "lifecycle" -> {
                    if (Boolean.getBoolean("smie.trace")) System.err.println(method.getName() + ": " + a[0]);
                    return null;
                }
                default -> {
                    return objectMethod(proxy, method, a);
                }
            }
        });
        Object policy = call(toolchains, "createInProcessExecutionPolicy");
        try (AutoCloseable session = (AutoCloseable) call(toolchains, "createBuildSession")) {
            return call(session, "executeOperation", operation, policy, logger);
        }
    }

    private void set(Object builder, String owner, String option, Object value) throws Exception {
        call(builder, "set", loader.loadClass(API + owner).getField(option).get(null), value);
    }

    private static List<Path> paths(List<String> files) {
        List<Path> out = new ArrayList<>(files.size());
        for (String f : files) out.add(Path.of(f));
        return out;
    }

    private static Object objectMethod(Object proxy, Method method, Object[] a) {
        return switch (method.getName()) {
            case "hashCode" -> System.identityHashCode(proxy);
            case "equals" -> proxy == a[0];
            case "toString" -> "Smie";
            default -> null;
        };
    }

    /** Calls a public method through the interface that declares it, because the implementing classes are internal. */
    private static Object call(Object target, String name, Object... args) throws Exception {
        for (Class<?> c = target.getClass(); c != null; c = c.getSuperclass()) {
            List<Class<?>> types = interfaces(c, new ArrayList<>());
            if (java.lang.reflect.Modifier.isPublic(c.getModifiers())) types.addFirst(c);
            for (Class<?> type : types) {
                for (Method m : type.getMethods()) {
                    if (m.getName().equals(name) && accepts(m.getParameterTypes(), args)) {
                        try {
                            return m.invoke(target, args);
                        } catch (InvocationTargetException e) {
                            if (e.getCause() instanceof Exception cause) throw cause;
                            throw e;
                        }
                    }
                }
            }
        }
        throw new NoSuchMethodException(target.getClass().getName() + "." + name);
    }

    private static List<Class<?>> interfaces(Class<?> type, List<Class<?>> out) {
        for (Class<?> i : type.getInterfaces()) {
            out.add(i);
            interfaces(i, out);
        }
        return out;
    }

    private static boolean accepts(Class<?>[] types, Object[] args) {
        if (types.length != args.length) return false;
        for (int i = 0; i < types.length; i++) {
            if (args[i] != null && !types[i].isPrimitive() && !types[i].isInstance(args[i])) return false;
        }
        return true;
    }
}
