package sample;
import com.apollographql.apollo.ApolloCall;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.util.*;
import java.util.concurrent.ExecutorService;
import javax.net.ssl.SSLSocketFactory;
import kotlinx.coroutines.BuildersKt;
import no.beint.vev.Db;
import org.springframework.context.ApplicationEventPublisher;
import org.springframework.context.event.EventListener;
import org.springframework.scheduling.annotation.Async;
import org.springframework.transaction.event.TransactionalEventListener;
import org.xbill.DNS.Lookup;
import sample.sql.Queries;

public class EdgeCases {
    public interface DomainEvent {}
    public static class OrderEvent implements DomainEvent {}
    public static class BaseAlertEvent {}
    public static class SubAlertEvent extends BaseAlertEvent {}
    public static class MarkerEvent {}
    public static class SafeAsyncEvent {}
    public static class SafeTxEvent {}

    private final Db db;
    private final ApplicationEventPublisher publisher;
    private final ExecutorService executor;

    public EdgeCases(Db db, ApplicationEventPublisher publisher, ExecutorService executor) {
        this.db = db;
        this.publisher = publisher;
        this.executor = executor;
    }

    public String useQuery(int id) {
        return db.read(tx -> {
            var row = Queries.find(tx, id);
            return row == null ? null : row.getName();
        });
    }

    // New external I/O sinks
    public void badApollo(ApolloCall call) { db.write(tx -> { call.execute(); return null; }); }
    public void badSocket() {
        db.write(tx -> {
            try { new Socket().connect(new InetSocketAddress("example.invalid", 80)); } catch (Exception ignored) {}
            return null;
        });
    }
    public void badSslFactory(SSLSocketFactory factory) {
        db.write(tx -> {
            try { factory.createSocket("example.invalid", 443); } catch (Exception ignored) {}
            return null;
        });
    }
    public void badDns(Lookup lookup) { db.write(tx -> { lookup.run(); return null; }); }

    // Synchronous java.util and runBlocking lambdas
    public void badForEach(List<String> items) { db.read(tx -> { items.forEach(x -> writeForEach()); return null; }); }
    public void badComputeIfAbsent(Map<String, String> map) { db.read(tx -> map.computeIfAbsent("k", k -> { writeCompute(); return k; })); }
    public void badOptionalOrElse(Optional<String> opt) { db.read(tx -> { opt.ifPresentOrElse(x -> {}, this::writeOptional); return null; }); }
    public void badRunBlocking(Lookup lookup) { db.write(tx -> { BuildersKt.runBlocking(() -> lookup.run()); return null; }); }

    // Async executor MUST NOT be followed as synchronous
    public void safeExecutorSubmit(Lookup lookup) { db.write(tx -> { executor.submit(() -> { writeAsync(); lookup.run(); }); return null; }); }

    // Spring synchronous EventListener tracing
    public void badSyncEventInRead() { db.read(tx -> { publisher.publishEvent(new OrderEvent()); return null; }); }
    public void badSupertypeEventInWrite(SubAlertEvent e) { db.write(tx -> { publisher.publishEvent(e); return null; }); }
    public void badMarkerEventInRead() { db.read(tx -> { publisher.publishEvent(new MarkerEvent()); return null; }); }

    // Must NOT false-positive: @Async, @TransactionalEventListener, untyped Object, afterCommit
    public void safeAsyncEventInWrite() { db.write(tx -> { publisher.publishEvent(new SafeAsyncEvent()); return null; }); }
    public void safeTxEventInWrite() { db.write(tx -> { publisher.publishEvent(new SafeTxEvent()); return null; }); }
    public void safeUntypedObjectInWrite(Object unknown) { db.write(tx -> { publisher.publishEvent(unknown); return null; }); }
    public void safeAfterCommitEvent() { db.write(tx -> { db.afterCommit(() -> publisher.publishEvent(new OrderEvent())); return null; }); }

    @EventListener public void onOrder(OrderEvent e) { writeOrder(); }
    @EventListener public void onBaseAlert(BaseAlertEvent e) { new Lookup().run(); }
    @EventListener(classes = { MarkerEvent.class }) public void onMarker() { writeMarker(); }
    @Async @EventListener public void onAsync(SafeAsyncEvent e) { new Lookup().run(); }
    @TransactionalEventListener public void onTxEvent(SafeTxEvent e) { new Lookup().run(); }

    private void writeForEach() { db.write(tx -> null); }
    private void writeCompute() { db.write(tx -> null); }
    private void writeOptional() { db.write(tx -> null); }
    private void writeOrder() { db.write(tx -> null); }
    private void writeMarker() { db.write(tx -> null); }
    private void writeAsync() { db.write(tx -> null); }
}
