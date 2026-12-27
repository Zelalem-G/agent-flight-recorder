# The demo agent in a container. See examples/docker-demo.
FROM python:3.13-slim
WORKDIR /app
# The packages first: Docker reuses this slow layer until requirements.txt changes.
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY agent.py .
USER nobody
ENTRYPOINT ["python", "agent.py"]
