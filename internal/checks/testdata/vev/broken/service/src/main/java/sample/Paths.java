package sample;
import java.net.InetSocketAddress;
import java.net.Socket;
import no.beint.vev.Db;
import org.springframework.scheduling.annotation.Scheduled;

public class Paths {
    private final Db db;
    public Paths(Db db) { this.db = db; }

    public void withTenant(Runnable r) { r.run(); }

    // Shortest path to sinkWrite is via shortHop (2 hops), not longHop1->longHop2 (3 hops),
    // and deadBranch cannot reach any sink.
    public void readWithMultiplePaths() {
        db.read(tx -> {
            deadBranch();
            longHop1();
            shortHop();
            return null;
        });
    }
    private void deadBranch() { deadLeaf(); }
    private void deadLeaf() {}
    private void longHop1() { longHop2(); }
    private void longHop2() { sinkWrite(); }
    private void shortHop() { sinkWrite(); }
    private void sinkWrite() { db.write(tx -> null); }

    // Clean read lambda should be pruned by reverse-BFS with zero violations.
    public void cleanRead() { db.read(tx -> { deadBranch(); return null; }); }

    // @Scheduled with explicit binder is safe; mixing binder + unbound ambient call still fails.
    @Scheduled public void safeScheduled() {
        withTenant(() -> db.tenantRead(tx -> null));
    }
    @Scheduled public void mixedScheduled() {
        withTenant(() -> db.tenantRead(tx -> null));
        unboundAmbient();
    }
    private void unboundAmbient() { db.tenantRead(tx -> null); }

    // writeNew still triggers EXTERNAL-IO-IN-TX via ioOnlyEdges.
    public void ioInWriteNew() {
        db.writeNew(tx -> {
            try { new Socket().connect(new InetSocketAddress("example.invalid", 80)); } catch (Exception ignored) {}
            return null;
        });
    }
}
