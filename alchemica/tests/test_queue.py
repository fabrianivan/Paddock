"""Group mode's split: the web process enqueues, worker processes claim and run, progress flows
back through the database. (Here both run in one event loop on a shared database.)"""

from __future__ import annotations

import asyncio
import time
from concurrent.futures import ThreadPoolExecutor

import httpx

from alchemica.agent import DryRunBackend
from alchemica.connections import ConnectionFactory
from alchemica.models import JobSpec
from alchemica.pipeline import JobManager
from alchemica.store import Store


def pair(settings, fakes, backend=None):
    fj, fg = fakes
    factory = ConnectionFactory(settings, jira_transport=lambda ws: httpx.MockTransport(fj.handler),
                                gh_transport=lambda ws: httpx.MockTransport(fg.handler))
    store = Store(settings.db_url)
    web = JobManager(settings, store, factory, role="web")
    worker = JobManager(settings, store, factory, backend_factory=backend or (lambda: DryRunBackend(delay=0)),
                        role="worker", worker_id="worker-1")
    return web, worker


async def until(predicate, timeout: float = 20) -> None:
    deadline = time.time() + timeout
    while not predicate():
        assert time.time() < deadline, "timed out"
        await asyncio.sleep(0.05)


async def test_web_enqueues_worker_runs_web_relays(settings, fakes) -> None:
    _, fg = fakes
    web, worker = pair(settings, fakes)
    await web.start()
    await worker.start()
    stop = asyncio.Event()
    running = asyncio.create_task(worker.run_worker(poll=0.05, stop=stop))
    try:
        everything = web.subscribe("*")
        job = await web.submit(JobSpec(source="jira", ref="WEB-1"))
        assert job["action"] == "full" and job["status"] == "queued" and web._tasks == {}  # web never runs jobs
        mine = web.subscribe(job["id"])
        await web.wait(job["id"])
        j = web.store.get_job(job["id"])
        assert j["status"] == "awaiting_approval" and j["claimed_by"] is None and j["action"] is None

        await until(lambda: not mine.empty())
        relayed = []
        await asyncio.sleep(0.4)  # one more relay tick
        while not mine.empty():
            msg = mine.get_nowait()
            if msg["kind"] == "event":
                relayed.append(msg["event"]["type"])
        assert {"agent.init", "agent.result", "diff"} <= set(relayed)  # the worker's progress, via the DB
        statuses = []
        while not everything.empty():
            statuses.append(everything.get_nowait()["job"]["status"])
        assert "awaiting_approval" in statuses

        await web.approve(job["id"])
        await web.wait(job["id"])
        assert web.store.get_job(job["id"])["status"] == "done" and len(fg.prs) == 1
    finally:
        stop.set()
        await running
        await worker.shutdown()
        await web.shutdown()


async def test_cancelling_a_job_a_worker_is_running(settings, fakes) -> None:
    started = asyncio.Event()

    class Slow:
        async def interrupt(self) -> None: ...

        async def run(self, prompt, cwd, ctx, emit, resume=None):
            started.set()
            await asyncio.sleep(60)

    web, worker = pair(settings, fakes, backend=lambda: Slow())
    await web.start()
    stop = asyncio.Event()
    running = asyncio.create_task(worker.run_worker(poll=0.05, stop=stop))
    try:
        job = await web.submit(JobSpec(source="jira", ref="WEB-1"))
        await asyncio.wait_for(started.wait(), 20)
        j = await web.cancel(job["id"])
        assert j["cancel_requested"] is True and j["status"] == "running"  # asked; the worker stops it
        await until(lambda: web.store.get_job(job["id"])["status"] == "cancelled")
        await until(lambda: web.store.get_job(job["id"])["claimed_by"] is None)
    finally:
        stop.set()
        await running
        await worker.shutdown()
        await web.shutdown()


async def test_cancelling_before_any_worker_picks_it_up(settings, fakes) -> None:
    web, worker = pair(settings, fakes)
    job = await web.submit(JobSpec(source="jira", ref="WEB-1"))
    assert (await web.cancel(job["id"]))["status"] == "cancelled"
    assert worker.store.claim_next("worker-1") is None


async def test_claims_are_exclusive(settings, fakes) -> None:
    web, _ = pair(settings, fakes)
    ids = {(await web.submit(JobSpec(source="adhoc", repo="code-alchemica/web-app", instructions=f"task {i}")))["id"] for i in range(8)}

    def drain(worker_id: str) -> list[str]:
        got = []
        while (job := web.store.claim_next(worker_id)) is not None:
            got.append(job["id"])
        return got

    with ThreadPoolExecutor(3) as pool:
        results = list(pool.map(drain, ["a", "b", "c"]))
    claimed = [jid for got in results for jid in got]
    assert sorted(claimed) == sorted(ids)  # every job once, none twice


async def test_jobs_of_a_vanished_worker_are_failed_and_retryable(settings, fakes) -> None:
    web, worker = pair(settings, fakes)
    job = await web.submit(JobSpec(source="jira", ref="WEB-1"))
    assert web.store.claim_next("crashed-worker")["id"] == job["id"]
    web.store.update_job(job["id"], status="running", heartbeat_at=time.time() - 3600)

    await worker.start()  # reaps orphans
    j = web.store.get_job(job["id"])
    assert j["status"] == "failed" and "worker running this job stopped" in j["error"] and j["claimed_by"] is None

    await web.retry(job["id"])
    stop = asyncio.Event()
    running = asyncio.create_task(worker.run_worker(poll=0.05, stop=stop))
    try:
        await web.wait(job["id"])
        assert web.store.get_job(job["id"])["status"] == "awaiting_approval"
    finally:
        stop.set()
        await running
        await worker.shutdown()
