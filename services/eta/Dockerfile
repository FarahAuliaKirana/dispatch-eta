FROM python:3.12-slim

ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 MODEL_DIR=/srv/model \
    OMP_NUM_THREADS=1 PROMETHEUS_MULTIPROC_DIR=/tmp/prom
WORKDIR /srv

COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

COPY app ./app
COPY model ./model

RUN useradd --system --uid 10001 eta
USER eta

EXPOSE 8000
# Each worker loads its own copy of the model (~1.5 MB); predict() is CPU-bound
# and holds the GIL, so processes scale where threads would not.
CMD ["sh", "-c", "rm -rf $PROMETHEUS_MULTIPROC_DIR && mkdir -p $PROMETHEUS_MULTIPROC_DIR && exec uvicorn app.main:app --host 0.0.0.0 --port 8000 --workers ${WORKERS:-4} --no-access-log"]
