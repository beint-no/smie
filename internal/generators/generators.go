package generators

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/beint-no/smie/internal/cache"
	"github.com/beint-no/smie/internal/config"
	"github.com/beint-no/smie/internal/maven"
	"github.com/beint-no/smie/internal/worker"
	"gopkg.in/yaml.v3"
)

//go:embed graphql/GraphqlCodegen.java
var embeddedGraphqlCodegenJava string

//go:embed graphql/GraphqlDocument.java
var embeddedGraphqlDocumentJava string

// RunAll executes all declared [[generators]] for a module (with CAS caching)
// and returns extra Kotlin dirs, Java dirs, and Resource dirs produced.
func RunAll(
	proj *config.Project,
	m *config.Module,
	deps *maven.Resolution,
	store *cache.Store,
	sc *cache.StatCache,
	pool *worker.Pool,
	noCache bool,
) (ktDirs, javaDirs, resDirs []string, err error) {
	if len(m.Generators) == 0 {
		return nil, nil, nil, nil
	}

	safeMod := strings.ReplaceAll(m.ID, ":", "__")
	for idx, gen := range m.Generators {
		genName := gen.Name
		if genName == "" {
			genName = fmt.Sprintf("gen_%d_%s", idx, gen.Kind)
		}
		outDir := gen.OutputDir
		if outDir == "" {
			outDir = filepath.Join(proj.RootDir, ".smie", "generated", safeMod, genName)
		} else if !filepath.IsAbs(outDir) {
			outDir = filepath.Join(m.Dir, outDir)
		}

		// Hash all inputs (files or directories)
		inputHash, err := hashGeneratorInputs(proj, m, gen, deps, sc)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("generator %s (%s): %w", genName, m.ID, err)
		}

		hit := false
		if !noCache {
			hit = store.GetDir(inputHash, outDir)
		}

		if !hit {
			tmpRoot := filepath.Join(proj.RootDir, ".smie", "tmp")
			if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
				return nil, nil, nil, err
			}
			tmp, err := os.MkdirTemp(tmpRoot, "gen-*")
			if err != nil {
				return nil, nil, nil, err
			}
			defer os.RemoveAll(tmp)
			switch gen.Kind {
			case "quiz-data":
				if err := runQuizData(proj, m, gen, tmp); err != nil {
					return nil, nil, nil, fmt.Errorf("generator %s (%s): %w", genName, m.ID, err)
				}
			case "graphql":
				if err := runGraphQL(proj, m, gen, tmp, pool); err != nil {
					return nil, nil, nil, fmt.Errorf("generator %s (%s): %w", genName, m.ID, err)
				}
			case "java-exec":
				if err := runJavaExec(proj, m, gen, tmp, deps, pool); err != nil {
					return nil, nil, nil, fmt.Errorf("generator %s (%s): %w", genName, m.ID, err)
				}
			case "exec":
				if err := runShellExec(proj, m, gen, tmp); err != nil {
					return nil, nil, nil, fmt.Errorf("generator %s (%s): %w", genName, m.ID, err)
				}
			default:
				return nil, nil, nil, fmt.Errorf("unknown generator kind %q in module %s", gen.Kind, m.ID)
			}
			files, dirs := generatorInputs(proj, m, gen)
			if err := sc.CheckUnchanged(files, dirs...); err != nil {
				return nil, nil, nil, err
			}
			if err := store.Publish(inputHash, tmp, outDir, noCache); err != nil {
				return nil, nil, nil, err
			}
		}

		switch gen.OutputKind {
		case "kotlin":
			ktDirs = append(ktDirs, outDir)
		case "java":
			javaDirs = append(javaDirs, outDir)
		case "resources":
			resDirs = append(resDirs, outDir)
		default:
			if gen.Kind == "quiz-data" {
				resDirs = append(resDirs, outDir)
			} else {
				ktDirs = append(ktDirs, outDir)
			}
		}
	}
	return ktDirs, javaDirs, resDirs, nil
}

// generatorsVersion changes whenever the code of a built-in generator does, which invalidates its cached output.
var generatorsVersion = func() string {
	sum := sha256.Sum256([]byte(embeddedGraphqlCodegenJava + embeddedGraphqlDocumentJava + smieJsonJava + graphqlMainJava + "quiz:1"))
	return hex.EncodeToString(sum[:8])
}()

func resolvePath(proj *config.Project, m *config.Module, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if strings.HasPrefix(p, "$ROOT/") {
		return filepath.Join(proj.RootDir, strings.TrimPrefix(p, "$ROOT/"))
	}
	return filepath.Join(m.Dir, p)
}

func expandVars(proj *config.Project, m *config.Module, outDir, s string) string {
	s = strings.ReplaceAll(s, "$ROOT", proj.RootDir)
	s = strings.ReplaceAll(s, "$MODULE", m.Dir)
	s = strings.ReplaceAll(s, "$OUT", outDir)
	return s
}

func hashGeneratorInputs(
	proj *config.Project,
	m *config.Module,
	gen config.GeneratorConfig,
	deps *maven.Resolution,
	sc *cache.StatCache,
) (string, error) {
	h := cache.NewKey()
	h.Write([]byte("gen:v2:" + generatorsVersion + ":" + gen.Kind + ":" + gen.Name + ":" + gen.Package + ":" + gen.MainClass + ":" + gen.ResourcesPrefix + "\n"))
	for _, a := range gen.Args {
		h.Write([]byte("arg:" + a + "\n"))
	}
	if len(gen.ClasspathDeps) > 0 {
		arts, err := deps.ToolClasspath(gen.ToolRoots(proj)...)
		if err != nil {
			return "", err
		}
		for _, a := range arts {
			h.Write([]byte("cp:" + a.Coord.String() + "=" + a.SHA256 + "\n"))
		}
	}
	for _, in := range declaredInputs(gen) {
		abs := resolvePath(proj, m, in)
		info, err := os.Stat(abs)
		if err != nil {
			return "", fmt.Errorf("input %s: %w", in, err)
		}
		if info.IsDir() {
			dh, err := sc.HashDir(abs)
			if err != nil {
				return "", err
			}
			h.Write([]byte("dir:" + in + "=" + dh + "\n"))
		} else {
			fh, err := sc.HashFile(abs)
			if err != nil {
				return "", err
			}
			h.Write([]byte("file:" + in + "=" + fh + "\n"))
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func declaredInputs(gen config.GeneratorConfig) []string {
	inputs := append([]string{}, gen.Inputs...)
	if gen.Schema != "" {
		inputs = append(inputs, gen.Schema)
	}
	sort.Strings(inputs)
	return inputs
}

func generatorInputs(proj *config.Project, m *config.Module, gen config.GeneratorConfig) (files, dirs []string) {
	for _, in := range declaredInputs(gen) {
		abs := resolvePath(proj, m, in)
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			dirs = append(dirs, abs)
		} else {
			files = append(files, abs)
		}
	}
	return files, dirs
}

// Inputs returns the absolute paths a generator reads.
func Inputs(proj *config.Project, m *config.Module, gen config.GeneratorConfig) []string {
	files, dirs := generatorInputs(proj, m, gen)
	return append(files, dirs...)
}

// runQuizData compiles and validates eteo quiz_data/*.yaml -> <outDir>/<prefix>/*.json in pure Go (~15ms).
func runQuizData(proj *config.Project, m *config.Module, gen config.GeneratorConfig, outDir string) error {
	if len(gen.Inputs) == 0 {
		return fmt.Errorf("quiz-data generator requires inputs directory")
	}
	srcDir := resolvePath(proj, m, gen.Inputs[0])
	targetDir := outDir
	if gen.ResourcesPrefix != "" {
		targetDir = filepath.Join(outDir, gen.ResourcesPrefix)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}

	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	var yamlFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".yaml") {
			yamlFiles = append(yamlFiles, filepath.Join(srcDir, e.Name()))
		}
	}
	sort.Strings(yamlFiles)
	if len(yamlFiles) == 0 {
		return fmt.Errorf("no quiz data YAML files found in %s", srcDir)
	}

	for _, yf := range yamlFiles {
		raw, err := os.ReadFile(yf)
		if err != nil {
			return err
		}
		var doc any
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("parse YAML %s: %w", filepath.Base(yf), err)
		}
		arr, ok := doc.([]any)
		if !ok {
			return fmt.Errorf("quiz data must be a YAML array: %s", yf)
		}
		for i, item := range arr {
			qMap, ok := item.(map[string]any)
			if !ok {
				return fmt.Errorf("%s question %d is not an object", filepath.Base(yf), i+1)
			}
			if err := validateQuizQuestion(qMap, fmt.Sprintf("%s question %d", filepath.Base(yf), i+1)); err != nil {
				return err
			}
		}
		jsonBytes, err := json.Marshal(arr)
		if err != nil {
			return err
		}
		base := strings.TrimSuffix(filepath.Base(yf), ".yaml") + ".json"
		if err := os.WriteFile(filepath.Join(targetDir, base), jsonBytes, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func validateQuizQuestion(q map[string]any, loc string) error {
	requireText := func(m map[string]any, key string) error {
		v, ok := m[key]
		if !ok {
			return fmt.Errorf("%s requires nonblank text for %s", loc, key)
		}
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return fmt.Errorf("%s requires nonblank text for %s", loc, key)
		}
		return nil
	}
	if err := requireText(q, "q"); err != nil {
		return err
	}
	if _, has := q["q_en"]; has {
		if err := requireText(q, "q_en"); err != nil {
			return err
		}
	}
	if _, has := q["hash_q"]; has {
		if err := requireText(q, "hash_q"); err != nil {
			return err
		}
	}
	qasRaw, ok := q["qas"].([]any)
	if !ok || len(qasRaw) < 2 {
		return fmt.Errorf("%s requires at least two answers", loc)
	}
	hasCorrect := false
	answers := make([]map[string]any, 0, len(qasRaw))
	for _, aRaw := range qasRaw {
		am, ok := aRaw.(map[string]any)
		if !ok {
			return fmt.Errorf("%s answer is not an object", loc)
		}
		if err := requireText(am, "qa"); err != nil {
			return err
		}
		if _, has := am["qa_en"]; has {
			if err := requireText(am, "qa_en"); err != nil {
				return err
			}
		}
		if _, has := am["hash_qa"]; has {
			if err := requireText(am, "hash_qa"); err != nil {
				return err
			}
		}
		if icRaw, has := am["ic"]; has {
			ic, ok := icRaw.(bool)
			if !ok {
				return fmt.Errorf("%s requires a boolean for ic", loc)
			}
			if ic {
				hasCorrect = true
			}
		}
		answers = append(answers, am)
	}
	if !hasCorrect {
		return fmt.Errorf("%s has no correct answer", loc)
	}
	for _, key := range []string{"qa", "qa_en"} {
		scores := make(map[string]bool)
		for _, am := range answers {
			lblRaw := am[key]
			if lblRaw == nil {
				lblRaw = am["qa"]
			}
			lbl := strings.ToLower(strings.TrimSpace(fmt.Sprint(lblRaw)))
			ic, _ := am["ic"].(bool)
			if prev, exists := scores[lbl]; exists && prev != ic {
				return fmt.Errorf("%s has conflicting scores for the same %s text", loc, key)
			}
			scores[lbl] = ic
		}
	}
	return nil
}

// runGraphQL runs Smie's self-contained embedded GraphQL Kotlin codegen in-process inside SmieWorker
// (zero dependency on build-logic/ or Groovy).
func runGraphQL(proj *config.Project, m *config.Module, gen config.GeneratorConfig, outDir string, pool *worker.Pool) error {
	runnerDir, err := worker.CompileTool("graphql", map[string]string{
		"SmieJson.java":        smieJsonJava,
		"GraphqlDocument.java": embeddedGraphqlDocumentJava,
		"GraphqlCodegen.java":  embeddedGraphqlCodegenJava,
		"SmieGraphqlMain.java": graphqlMainJava,
	}, nil)
	if err != nil {
		return err
	}
	schemaPath := resolvePath(proj, m, gen.Schema)
	docsDir := resolvePath(proj, m, gen.Inputs[0])
	resp, err := pool.JavaExec([]string{runnerDir}, "smie.graphql.SmieGraphqlMain", []string{schemaPath, docsDir, gen.Package, outDir})
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != "" {
			return fmt.Errorf("GraphQL codegen failed: %s", resp.Error)
		}
		if len(resp.Diagnostics) > 0 {
			return fmt.Errorf("GraphQL codegen failed: %s", resp.Diagnostics[0].Message)
		}
		return fmt.Errorf("GraphQL codegen failed")
	}
	return nil
}

func runJavaExec(
	proj *config.Project,
	m *config.Module,
	gen config.GeneratorConfig,
	outDir string,
	deps *maven.Resolution,
	pool *worker.Pool,
) error {
	var cp []string
	arts, err := deps.ToolClasspath(gen.ToolRoots(proj)...)
	if err != nil {
		return err
	}
	for _, a := range arts {
		cp = append(cp, a.Path)
	}
	args := make([]string, len(gen.Args))
	for i, a := range gen.Args {
		args[i] = expandVars(proj, m, outDir, a)
	}
	resp, err := pool.JavaExec(cp, gen.MainClass, args)
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.Error != "" {
			return fmt.Errorf("%s", resp.Error)
		}
		if len(resp.Diagnostics) > 0 {
			return fmt.Errorf("%s", resp.Diagnostics[0].Message)
		}
		return fmt.Errorf("java-exec %s failed", gen.MainClass)
	}
	return nil
}

func runShellExec(proj *config.Project, m *config.Module, gen config.GeneratorConfig, outDir string) error {
	if len(gen.Args) == 0 {
		return fmt.Errorf("exec generator requires args")
	}
	expanded := make([]string, len(gen.Args))
	for i, a := range gen.Args {
		expanded[i] = expandVars(proj, m, outDir, a)
	}
	cmd := exec.Command(expanded[0], expanded[1:]...)
	cmd.Dir = m.Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v\n%s", err, string(out))
	}
	return nil
}

const smieJsonJava = `package smie.graphql;

import java.util.*;

final class SmieJson {
    static Object parse(String s) {
        int[] p = {0};
        return readVal(s, p);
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
        if (s.startsWith("true", p[0])) { p[0] += 4; return Boolean.TRUE; }
        if (s.startsWith("false", p[0])) { p[0] += 5; return Boolean.FALSE; }
        if (s.startsWith("null", p[0])) { p[0] += 4; return null; }
        int start = p[0];
        while (p[0] < s.length() && ",]} \t\r\n".indexOf(s.charAt(p[0])) < 0) p[0]++;
        String num = s.substring(start, p[0]);
        if (num.contains(".") || num.contains("e") || num.contains("E")) return Double.parseDouble(num);
        long lv = Long.parseLong(num);
        if (lv >= Integer.MIN_VALUE && lv <= Integer.MAX_VALUE) return (int) lv;
        return lv;
    }

    private static Map<String, Object> readObj(String s, int[] p) {
        Map<String, Object> m = new LinkedHashMap<>();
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
                    case '/' -> sb.append('/');
                    case 'n' -> sb.append('\n');
                    case 'r' -> sb.append('\r');
                    case 't' -> sb.append('\t');
                    case 'b' -> sb.append('\b');
                    case 'f' -> sb.append('\f');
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
}
`

const graphqlMainJava = `package smie.graphql;

import java.nio.file.*;
import java.util.*;

public class SmieGraphqlMain {
    public static void main(String[] args) throws Exception {
        Path schemaPath = Paths.get(args[0]);
        Path docsDir = Paths.get(args[1]);
        String pkg = args[2];
        Path outDir = Paths.get(args[3]);

        String schema = Files.readString(schemaPath);
        Map<String, String> docs = new TreeMap<>();
        try (var walk = Files.walk(docsDir)) {
            for (Path p : (Iterable<Path>) walk.filter(x -> Files.isRegularFile(x) && x.toString().endsWith(".graphql"))::iterator) {
                docs.put(p.getFileName().toString(), Files.readString(p));
            }
        }
        var generated = new GraphqlCodegen(schema, docs, pkg).generate();
        for (var e : generated.entrySet()) {
            Path target = outDir.resolve(e.getKey());
            Files.createDirectories(target.getParent());
            Files.writeString(target, e.getValue());
        }
    }
}
`
