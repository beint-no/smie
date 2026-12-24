package no.beint.vev.benchmark;

import no.beint.vev.Session;
import no.beint.vev.reai.fixture.Queries;
import org.openjdk.jmh.annotations.*;
import java.math.BigDecimal;
import java.util.Objects;
import java.util.concurrent.TimeUnit;

/** Atomic upsert SQL via Vev versus equivalent handwritten JDBC on the same real table. */
@State(Scope.Thread) @BenchmarkMode(Mode.AverageTime) @OutputTimeUnit(TimeUnit.MICROSECONDS)
public class SettingsWriteBenchmark {
    @Param({"insert","update","unchanged"}) public String operation;
    @Param({"null","12.50"}) public String value;
    private ReaiFixture fixture;
    private BigDecimal amount;
    private int tenant;
    private String sql;
    private boolean verifying;
    @Setup(Level.Trial) public void setup() throws Exception {
        fixture=new ReaiFixture();
        tenant=operation.equals("insert")?2:1;
        amount=value.equals("null")?null:new BigDecimal(value);
        sql=ReaiFixture.sql("saveDefaultHourlyRate");
        try(var statement=fixture.connection.prepareStatement("INSERT INTO project_settings(tenant_id,default_hourly_rate) VALUES(1,?)")) {
            statement.setBigDecimal(1,operation.equals("unchanged")?amount:new BigDecimal("10.00"));statement.executeUpdate();
        }
        fixture.connection.commit();
        verifying=true;
        try {
            if(!Objects.equals(amount,generatedSettingsSave()) || !Objects.equals(amount,jdbcSettingsSave()))
                throw new IllegalStateException("Write result parity failed");
        }finally {verifying=false;}
    }
    private void checkStored() throws java.sql.SQLException {
        if(!verifying)return;
        try(var statement=fixture.connection.prepareStatement("SELECT default_hourly_rate FROM project_settings WHERE tenant_id=?")) {
            statement.setInt(1,tenant);
            try(var rows=statement.executeQuery()) {
                if(!rows.next() || !Objects.equals(amount,rows.getBigDecimal(1)) || rows.next())throw new IllegalStateException("Stored write state parity failed");
            }
        }
    }
    @Benchmark public BigDecimal generatedSettingsSave() throws Exception {
        try {
            var result=Session.borrowTenantWrite(fixture.connection, tenant, tx -> Queries.saveDefaultHourlyRate(tx, amount)).getDefaultHourlyRate();
            checkStored();return result;
        }finally {fixture.connection.rollback();}
    }
    @Benchmark public BigDecimal jdbcSettingsSave() throws Exception {
        try(var statement=fixture.connection.prepareStatement(sql)) {
            statement.setInt(1,tenant);statement.setObject(2,amount,java.sql.Types.NUMERIC);
            try(var rows=statement.executeQuery()) {
                if(!rows.next())throw new IllegalStateException("Expected one settings row");
                var result=rows.getBigDecimal(1);
                if(rows.next())throw new IllegalStateException("Multiple settings rows");
                checkStored();return result;
            }
        }finally {fixture.connection.rollback();}
    }
    @TearDown(Level.Trial) public void close() throws Exception {
        if(fixture!=null)fixture.close();
    }
}
