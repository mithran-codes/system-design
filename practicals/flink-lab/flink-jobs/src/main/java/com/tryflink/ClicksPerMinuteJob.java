package com.tryflink;

import java.io.BufferedReader;
import java.io.BufferedWriter;
import java.io.IOException;
import java.io.InputStreamReader;
import java.io.OutputStreamWriter;
import java.net.Socket;
import java.nio.charset.StandardCharsets;

import org.apache.flink.api.common.functions.MapFunction;
import org.apache.flink.configuration.Configuration;
import org.apache.flink.streaming.api.datastream.DataStream;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.functions.sink.RichSinkFunction;
import org.apache.flink.table.api.Table;
import org.apache.flink.table.api.bridge.java.StreamTableEnvironment;
import org.apache.flink.types.Row;

public final class ClicksPerMinuteJob {
    private static final String SOURCE_DDL =
            "CREATE TABLE youtube_inbound_stream ("
            + "videoid STRING, `timestamp` STRING, "
            + "click_time AS TO_TIMESTAMP(`timestamp`, 'yyyy-MM-dd HH:mm:ss'), "
            + "WATERMARK FOR click_time AS click_time - INTERVAL '10' SECOND"
            + ") WITH ("
            + "'connector' = 'kafka', 'topic' = 'youtube-clicks', "
            + "'properties.bootstrap.servers' = 'kafka:9092', "
            + "'properties.group.id' = 'flink-analysis-group', "
            + "'scan.startup.mode' = 'earliest-offset', 'format' = 'json')";

    private static final String AGGREGATION_SQL =
            "SELECT videoid, TUMBLE_START(click_time, INTERVAL '1' MINUTE) AS window_start, "
            + "COUNT(*) AS click_count FROM youtube_inbound_stream "
            + "GROUP BY videoid, TUMBLE(click_time, INTERVAL '1' MINUTE)";

    public static void main(String[] args) throws Exception {
        StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
        StreamTableEnvironment tables = StreamTableEnvironment.create(env);
        tables.getConfig().getConfiguration().setString("pipeline.name", "clicks-per-minute");
        tables.getConfig().getConfiguration().setString("table.exec.mini-batch.enabled", "true");
        tables.getConfig().getConfiguration().setString("table.exec.mini-batch.allow-latency", "5s");
        tables.getConfig().getConfiguration().setString("table.exec.mini-batch.size", "5000");
        tables.executeSql(SOURCE_DDL);

        Table aggregates = tables.sqlQuery(AGGREGATION_SQL);
        DataStream<Row> rows = tables.toDataStream(aggregates);
        DataStream<String> json = rows.map((MapFunction<Row, String>) row -> toJson(row));
        json.addSink(new FakeDBSink("fake-db", 9000))
                .name("FakeDB")
                .setParallelism(1);
        env.execute("clicks-per-minute");
    }

    private static String toJson(Row row) {
        String videoId = String.valueOf(row.getField(0)).replace("\\", "\\\\").replace("\"", "\\\"");
        String windowStart = String.valueOf(row.getField(1)).replace("\"", "\\\"");
        long clickCount = ((Number) row.getField(2)).longValue();
        return "{\"videoid\":\"" + videoId + "\",\"window_start\":\"" + windowStart
                + "\",\"click_count\":" + clickCount + "}";
    }

    private static final class FakeDBSink extends RichSinkFunction<String> {
        private final String host;
        private final int port;
        private transient Socket socket;
        private transient BufferedWriter writer;
        private transient BufferedReader reader;

        private FakeDBSink(String host, int port) {
            this.host = host;
            this.port = port;
        }

        @Override
        public void open(Configuration parameters) throws IOException {
            socket = new Socket(host, port);
            writer = new BufferedWriter(new OutputStreamWriter(socket.getOutputStream(), StandardCharsets.UTF_8));
            reader = new BufferedReader(new InputStreamReader(socket.getInputStream(), StandardCharsets.UTF_8));
        }

        @Override
        public void invoke(String value) throws Exception {
            writer.write(value);
            writer.newLine();
            writer.flush();
            String response = reader.readLine();
            if (!"OK".equals(response)) {
                throw new IOException("FakeDB returned an invalid acknowledgement: " + response);
            }
        }

        @Override
        public void close() throws IOException {
            if (socket != null) {
                socket.close();
            }
        }
    }
}
