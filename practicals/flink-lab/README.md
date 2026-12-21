# Flink load lab

A local lab for load-testing and tuning Apache Flink. A simulator replays realistic YouTube-style click traffic into Kafka. Flink counts clicks per video per minute and writes the results to a FakeDB with configurable write latency, which makes the effects of backpressure and tuning visible.

## Architecture

```mermaid
flowchart LR
  G["generate-fake-clicks-data.py<br/>Zipf popularity · daily traffic curve"] -- CSV --> S["run-sim.py<br/>replays on a simulated clock"]
  S -- "JSON events" --> K[("Kafka (Redpanda)<br/>youtube-clicks")]
  K --> F["Flink 1.18<br/>1-min tumbling count per video"]
  F -- writes --> DB[("FakeDB<br/>simulated write latency<br/>metrics :8090")]
  CP["Control panel (Flask) :5000<br/>start · pause · speed · traffic chart"] -. drives .-> S
  CP -. "docker compose · flink run" .-> F
```

| Component | What it does |
|---|---|
| `generate-fake-clicks-data.py` | Generates 100,000 clicks across 500 videos. Popularity follows **Zipf's law** (a few viral videos get most clicks). Traffic follows a **daily sine curve** with Poisson noise, peaking at 8 PM |
| `run-sim.py` + `simulation_clock.py` | Sends events to Kafka in timestamp order on a simulated clock that can be sped up, slowed down or paused |
| Flink job (Java) | `flink-jobs/.../ClicksPerMinuteJob.java`: aggregates clicks per video per minute and writes to FakeDB. Built with Maven inside Docker |
| Flink SQL | `sql/clicks-per-minute.sql`: the same aggregation as an SQL script, with a 10s watermark and mini-batching, for interactive experiments |
| `fake-db/fake_db.py` | A sink that waits `FAKE_DB_WRITE_DELAY_MS` per write, acknowledges, discards the record and exposes throughput and latency metrics |
| `app.py` + `control-panel.html` | Builds the job, starts the stack, submits the job and drives the simulator. It shows a live traffic chart |

## Quick start

Requires Docker and Python 3.

```sh
python3 -m pip install -r requirements.txt   # Flask, the Kafka client and NumPy
python3 app.py
```

Open http://localhost:5000 and press **Play**. The control panel builds the Flink job, starts the containers, submits the job and starts sending traffic.

## Running it manually

```sh
# 1. Start Kafka, Flink and FakeDB
docker compose up -d

# 2. Generate the click data (writes youtube-clicks.csv)
python3 generate-fake-clicks-data.py

# 3. Replay the clicks into Kafka
python3 run-sim.py

# 4. Run the aggregation in Flink's SQL Client
docker compose exec jobmanager ./bin/sql-client.sh -f /opt/flink/sql/clicks-per-minute.sql
```

The SQL Client shows clicks **per video per simulated minute**. For an interactive prompt, run `docker compose exec jobmanager ./bin/sql-client.sh`.

To restart cleanly, run `docker compose down --remove-orphans && docker compose up -d`.

## Monitoring

| What | Where |
|---|---|
| Control panel and traffic chart | http://localhost:5000 |
| Flink dashboard | http://localhost:8081 |
| Kafka console (Redpanda) | http://localhost:8080/overview |
| FakeDB metrics | http://localhost:8090/metrics |
| Raw events | `docker compose exec kafka rpk topic consume youtube-clicks` |

## Tests

```sh
python3 -m unittest test_traffic_metrics test_simulation_clock test_simulator_producer
node test_traffic_chart.cjs
```

## Troubleshooting

- Run `docker compose ps` to check that every container is up, and `docker compose logs <service>` for any that aren't.
- To check that a port is reachable from the host, run `nc -zv 127.0.0.1 19092`.
- To debug from inside the Docker network, run `docker run --rm -it --network flink-lab_default alpine sh`. Run `docker network ls` to see the network names.
