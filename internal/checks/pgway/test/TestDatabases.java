package smie.pgway;

import java.io.InputStream;
import java.nio.file.Path;
import java.util.Properties;
import java.util.concurrent.atomic.AtomicInteger;
import org.postgresql.ds.PGSimpleDataSource;

/** Empty databases on the PostgreSQL that the Go test started. */
final class TestDatabases {
    private static final AtomicInteger NEXT = new AtomicInteger();

    static PGSimpleDataSource create() throws Exception {
        var server = new Properties();
        try (InputStream in = TestDatabases.class.getResourceAsStream("/server.properties")) {
            server.load(in);
        }
        String name = "pgway_test_" + ProcessHandle.current().pid() + "_" + NEXT.incrementAndGet();
        var admin = SmiePgwayCompactor.database(server.getProperty("url") + "postgres", server.getProperty("user"), server.getProperty("password"));
        try (var connection = admin.getConnection(); var statement = connection.createStatement()) {
            statement.execute("CREATE DATABASE " + name + " TEMPLATE template0");
        }
        return SmiePgwayCompactor.database(server.getProperty("url") + name, server.getProperty("user"), server.getProperty("password"));
    }

    static SmiePgwayCompactor.Summary compact(Path migrations) throws Exception {
        return SmiePgwayCompactor.compact(migrations, "public", create(), create());
    }
}
