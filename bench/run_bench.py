#!/usr/bin/env python3
"""Benchmark Smie vs Gradle 9.9.4 on a 15-module Kotlin project."""

import os
import shutil
import subprocess
import tempfile
import time
from pathlib import Path

SMIE_BIN = "/Users/gregtaube/r/smie/smie"
GRADLE_WRAPPER_SRC = "/Users/gregtaube/r/riss"


def run_timed(cmd: list[str], cwd: Path, env: dict[str, str] | None = None) -> tuple[float, int, str]:
    merged_env = os.environ.copy()
    if env:
        merged_env.update(env)
    t0 = time.perf_counter()
    p = subprocess.run(cmd, cwd=cwd, env=merged_env, capture_output=True, text=True)
    dt = (time.perf_counter() - t0) * 1000.0
    return dt, p.returncode, p.stdout + p.stderr


def create_project(root: Path, num_modules: int = 15) -> None:
    # Copy gradlew + wrapper from existing repo
    shutil.copy(f"{GRADLE_WRAPPER_SRC}/gradlew", root / "gradlew")
    os.chmod(root / "gradlew", 0o755)
    shutil.copytree(f"{GRADLE_WRAPPER_SRC}/gradle/wrapper", root / "gradle" / "wrapper")

    (root / "gradle.properties").write_text(
        """org.gradle.caching=true
org.gradle.configuration-cache=true
org.gradle.parallel=true
org.gradle.jvmargs=-Xmx2g -XX:+UseParallelGC -Dfile.encoding=UTF-8
kotlin.compiler.execution.strategy=in-process
"""
    )

    modules = [f"mod{i:02d}" for i in range(num_modules)]
    includes = "\n".join(f'include("{m}")' for m in modules)
    (root / "settings.gradle.kts").write_text(
        f"""rootProject.name = "bench"
dependencyResolutionManagement {{
    repositories {{ mavenCentral() }}
}}
{includes}
"""
    )

    (root / "build.gradle.kts").write_text(
        """plugins {
    kotlin("jvm") version "2.5.20-Beta1" apply false
}
"""
    )

    for i, m in enumerate(modules):
        mdir = root / m
        src = mdir / "src" / "main" / "kotlin" / "bench" / m
        src.mkdir(parents=True, exist_ok=True)
        dep_line = f'    implementation(project(":{modules[i-1]}"))' if i > 0 else ""
        (mdir / "build.gradle.kts").write_text(
            f"""plugins {{
    kotlin("jvm")
}}
dependencies {{
{dep_line}
}}
"""
        )
        call_prev = f"bench.{modules[i-1]}.Helper{i-1:02d}.compute(x)" if i > 0 else "x"
        (src / f"Helper{i:02d}.kt").write_text(
            f"""package bench.{m}

object Helper{i:02d} {{
    fun compute(x: Int): Int {{
        val base = {i + 1}
        return {call_prev} + base
    }}
}}
"""
        )


def main() -> None:
    with tempfile.TemporaryDirectory(prefix="smie-bench-") as tmp:
        root = Path(tmp)
        create_project(root, num_modules=15)

        # Generate smie.toml files using smie import-gradle
        dt, rc, out = run_timed([SMIE_BIN, "import-gradle", "."], root)
        assert rc == 0, out
        # Add kotlin version to root smie.toml (since bench root used plugins DSL instead of libs.versions.toml)
        toml_text = (root / "smie.toml").read_text()
        toml_text = toml_text.replace('kotlin = "2.1.20"', 'kotlin = "2.5.20-Beta1"').replace('jvm = "21"', 'jvm = "25"')
        (root / "smie.toml").write_text(toml_text)

        # Warm Smie worker compilation & lockfile once, then benchmark cleanly
        smie_home = root / ".smie_home"
        env = {"SMIE_HOME": str(smie_home)}
        run_timed([SMIE_BIN, "build"], root, env)
        run_timed([SMIE_BIN, "clean"], root, env)

        # Warm Gradle daemon once
        print("Warming Gradle daemon...")
        dt, rc, out = run_timed(["./gradlew", "assemble"], root)
        assert rc == 0, out

        results = []

        # 1. Clean build (no-cache for smie vs clean assemble for Gradle)
        run_timed(["./gradlew", "clean", "--no-build-cache"], root)
        g_cold, rc, _ = run_timed(["./gradlew", "assemble", "--no-build-cache", "--rerun-tasks"], root)
        assert rc == 0

        run_timed(["./gradlew", "clean", "--no-build-cache"], root)
        g_nodaemon, rc, _ = run_timed(["./gradlew", "assemble", "--no-build-cache", "--rerun-tasks", "--no-daemon"], root)
        assert rc == 0

        run_timed([SMIE_BIN, "clean"], root, env)
        s_cold, rc, out = run_timed([SMIE_BIN, "build", "--no-cache"], root, env)
        assert rc == 0, out

        results.append(("Cold build (15 modules)", f"{g_cold:.0f} ms (daemon) / {g_nodaemon:.0f} ms (--no-daemon)", f"{s_cold:.0f} ms (daemonless)"))

        # 2. No-op build
        g_noop, rc, _ = run_timed(["./gradlew", "assemble"], root)
        assert rc == 0
        s_noop, rc, _ = run_timed([SMIE_BIN, "build"], root, env)
        assert rc == 0
        results.append(("No-op up-to-date build", f"{g_noop:.0f} ms (warm daemon)", f"{s_noop:.0f} ms (daemonless)"))

        # 3. Implementation-only edit in mod00 (root of 15-module chain!)
        mod0_file = root / "mod00" / "src" / "main" / "kotlin" / "bench" / "mod00" / "Helper00.kt"
        mod0_file.write_text(
            """package bench.mod00

object Helper00 {
    fun compute(x: Int): Int {
        val base = 42
        return x + base
    }
}
"""
        )
        g_impl, rc, _ = run_timed(["./gradlew", "assemble"], root)
        assert rc == 0
        s_impl, rc, out = run_timed([SMIE_BIN, "build"], root, env)
        assert rc == 0, out
        results.append(("Impl-only edit in root mod00", f"{g_impl:.0f} ms (warm daemon)", f"{s_impl:.0f} ms (daemonless)"))

        # Stop Gradle daemon created during bench
        subprocess.run(["./gradlew", "--stop"], cwd=root, capture_output=True)

        print("\n=== Benchmark Results (15-module Kotlin project) ===")
        print(f"{'Scenario':<32} | {'Gradle 9.9.4':<38} | {'Smie 1.0.0'}")
        print("-" * 100)
        for name, g, s in results:
            print(f"{name:<32} | {g:<38} | {s}")


if __name__ == "__main__":
    main()
