#!/usr/bin/env python3
"""Builds and runs an independent application on the packed release, as downloaded from a Maven repository."""
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import os
import subprocess
import tempfile
import threading
import tomllib
import zipfile

root = Path(__file__).resolve().parents[1]
version = tomllib.loads((root / "smie.toml").read_text())["workspace"]["version"]


class Repository(SimpleHTTPRequestHandler):
    def log_message(self, *_):
        pass


def write(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)


def query(kind: str, name: str, sql: str, *directives: str) -> str:
    return "\n".join([f"-- vev.name: {name} :{kind}", *(f"-- vev.{d}" for d in directives), sql, ""])


with tempfile.TemporaryDirectory(prefix="vev-release-consumer-") as temporary:
    repository, consumer, home = (Path(temporary, name) for name in ("repository", "consumer", "home"))
    with zipfile.ZipFile(root / f".smie/bundle/vev-{version}.zip") as archive:
        for name in archive.namelist():
            if not (repository / name).resolve().is_relative_to(repository.resolve()):
                raise SystemExit("Unsafe release archive entry")
        archive.extractall(repository)
    server = ThreadingHTTPServer(("127.0.0.1", 0), partial(Repository, directory=repository))
    threading.Thread(target=server.serve_forever, daemon=True).start()

    # An empty Smie home, so nothing can come from an earlier build of the same version.
    env = os.environ | {"SMIE_HOME": str(home), "SMIE_NO_DAEMON": "1"}

    def smie(*args: str, fails_with: tuple[str, ...] = ()) -> None:
        result = subprocess.run(["smie", *args], cwd=consumer, env=env, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        missing = [text for text in fails_with if text not in result.stdout]
        if (result.returncode == 0) == bool(fails_with) or missing:
            raise SystemExit(f"smie {' '.join(args)} ended with {result.returncode}, missing {missing}:\n{result.stdout}")

    write(consumer / "smie.toml", f"""
[workspace]
name = "consumer"
group = "sample"
version = "1"
kotlin = "2.5.20-Beta1"
vev = "{version}"
modules = ["storage", "app"]
repositories = ["http://127.0.0.1:{server.server_port}", "https://repo.maven.apache.org/maven2"]
""")
    storage = """
main = "sample.ConsumerKt"
deps = ["org.postgresql:postgresql:42.7.15", "no.beint.vev:compiler:VERSION"]
kotlin_args = [KOTLIN_ARGS]

[vev]
enabled = true
package = "sample.sql"
""".replace("VERSION", version)
    strict = storage.replace("KOTLIN_ARGS", '"-Wextra", "-Werror", "-Xreturn-value-checker=full"')
    write(consumer / "storage/smie.toml", strict)
    write(consumer / "app/smie.toml", f'deps = [":storage", "no.beint.vev:runtime:{version}"]\n')
    write(consumer / "storage/src/main/resources/db/migration/V1__customer.sql",
          "CREATE TABLE customer(id int,tenant_id int NOT NULL,name text NOT NULL,note text,PRIMARY KEY(id,tenant_id));")
    for name, text in {
        "create": query("exec", "create", "INSERT INTO customer(id,tenant_id,name) VALUES(:id,:tenantId,:name);"),
        "find": query("optional", "find", "SELECT id,name FROM customer WHERE tenant_id=:tenantId AND id=:id;", "type: id CustomerId"),
        "rename": query("exec", "rename", "UPDATE customer SET name=:name,note=:note WHERE tenant_id=:tenantId AND id=:id;", "nullable: note"),
        "lock": query("void", "lock", "SELECT pg_advisory_xact_lock(hashtextextended(:key, 0));", "scope: global"),
        "export": query("stream", "export", "SELECT id,name FROM customer WHERE tenant_id=:tenantId ORDER BY id;"),
        "count": query("one", "count", "SELECT count(*) AS total FROM customer WHERE tenant_id=:tenantId;"),
        "list": query("many", "list", "SELECT id,name FROM customer WHERE tenant_id=:tenantId ORDER BY id LIMIT :limit::int;"),
    }.items():
        write(consumer / f"storage/src/main/sql/{name}.sql", text)
    source = consumer / "storage/src/main/kotlin/sample/Consumer.kt"
    valid = """
package sample
import no.beint.vev.Db
import no.beint.vev.compiler.Postgres
import org.postgresql.ds.PGSimpleDataSource
import sample.sql.CustomerId
import sample.sql.Queries
import java.nio.file.Path

fun name(db: Db, tenant: Int): String? = db.read(tenant) { Queries.find(it, CustomerId(1))?.name }

fun main(args: Array<String>) {
    Postgres("").use { pg ->
        pg.migrate(Path.of(args.single()))
        val db = Db(PGSimpleDataSource().apply { setURL(pg.url()); user = pg.user(); password = pg.password() })
        db.write(7) {
            Queries.create(it, 1, "first")
            Queries.lock(it, "customer")
            Queries.rename(it, "synthetic", null, 1)
        }
        val seen = mutableListOf<String>()
        db.read(7) { Queries.export(it) { row -> seen += row.name } }
        check(seen == listOf("synthetic"))
        check(db.read(7) { Queries.count(it).total + Queries.list(it, 5).size } == 2L)
        check(name(db, 7) == "synthetic")
        check(name(db, 8) == null)
        check(db.read(7) { JavaConsumer.name(it) } == "synthetic")
        println("Published Kotlin/Java consumer and tenant isolation verified")
    }
}
"""
    write(source, valid)
    write(consumer / "storage/src/main/java/sample/JavaConsumer.java",
          "package sample; import no.beint.vev.TenantReadScope; public class JavaConsumer { "
          "public static String name(TenantReadScope tx) { return sample.sql.Queries.find(tx, 1).getName(); } }")
    client = consumer / "app/src/main/kotlin/app/Client.kt"
    public_only = "package app\nfun customer(db: no.beint.vev.Db): String? = sample.name(db, 7)\n"
    write(client, public_only)
    try:
        # Generated code has no warnings, also with Kotlin's strictest settings.
        smie("check")
        smie("run", "storage", "--", str(consumer / "storage/src/main/resources/db/migration"))

        # Ignoring a result is an error with the return value checker.
        write(source, valid + "\nfun ignored(tx: no.beint.vev.TenantReadScope) { Queries.count(tx) }\n")
        smie("build", fails_with=("Unused return value of 'count'",))
        write(source, valid)

        # Queries, rows and value classes stay inside the module that owns the SQL.
        write(client, "package app\ninternal fun row(tx: no.beint.vev.TenantReadScope): sample.sql.FindRow? = sample.sql.Queries.find(tx, 1)\n"
                      "internal fun id(value: Int) = sample.sql.CustomerId(value)\n")
        smie("build", fails_with=("Queries", "FindRow", "CustomerId", "internal"))
        write(client, public_only)

        # The other compiler settings applications use.
        for arguments in ('"-Wextra", "-Werror"', ""):
            write(consumer / "storage/smie.toml", storage.replace("KOTLIN_ARGS", arguments))
            smie("build")
    finally:
        subprocess.run(["smie", "pg", "stop"], cwd=consumer, env=env, stdout=subprocess.DEVNULL, check=False)
        server.shutdown()
print(f"Vev {version} works for an independent Kotlin and Java application")
