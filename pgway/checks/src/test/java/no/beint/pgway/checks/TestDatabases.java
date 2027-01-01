package no.beint.pgway.checks;

import java.nio.file.Path;
import no.beint.pgway.testsupport.Pg19TestCluster;
import org.postgresql.ds.PGSimpleDataSource;

final class TestDatabases {
    static PGSimpleDataSource create() throws Exception {
        var cluster = Pg19TestCluster.shared();
        return MigrationCompactor.database(cluster.url(cluster.createDatabase("checks")), cluster.user(), cluster.password());
    }

    static MigrationCompactor.Summary compact(Path migrations) throws Exception {
        return MigrationCompactor.compact(migrations, "public", create(), create());
    }
}
