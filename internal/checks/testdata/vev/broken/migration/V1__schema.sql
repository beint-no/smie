CREATE SCHEMA external_svc;
CREATE TABLE alpha(id int PRIMARY KEY, name text NOT NULL);
CREATE TABLE beta(id int PRIMARY KEY, label text NOT NULL);
CREATE TABLE trigger_audit(id int PRIMARY KEY);
CREATE FUNCTION record_audit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO trigger_audit(id) VALUES (NEW.id) ON CONFLICT DO NOTHING;
    RETURN NEW;
END;
$$;
CREATE TRIGGER alpha_audit AFTER INSERT ON alpha FOR EACH ROW EXECUTE FUNCTION record_audit();
CREATE TABLE obsolete_table(id int PRIMARY KEY);
CREATE TABLE external_svc.ignored_schema_table(id int PRIMARY KEY);
