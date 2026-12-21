# Flink with the Kafka source, JDBC sink and Postgres driver baked in, so the
# jars are downloaded once at build time instead of on every container start.
# Connector versions must match the Flink version (1.18).
FROM flink:1.18.1-scala_2.12
RUN wget -q -P /opt/flink/lib/ \
      https://repo1.maven.org/maven2/org/apache/flink/flink-sql-connector-kafka/3.1.0-1.18/flink-sql-connector-kafka-3.1.0-1.18.jar \
      https://repo1.maven.org/maven2/org/apache/flink/flink-connector-jdbc/3.1.2-1.18/flink-connector-jdbc-3.1.2-1.18.jar \
      https://repo1.maven.org/maven2/org/postgresql/postgresql/42.7.4/postgresql-42.7.4.jar
