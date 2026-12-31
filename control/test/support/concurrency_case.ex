defmodule SymmetryControl.ConcurrencyCase do
  @moduledoc """
  Real connections and real commits, for lock-order and race invariants only.

  Always `async: false`: the sandbox runs in global `:auto` mode, so each process
  gets its own PostgreSQL backend. Committed rows are wiped after every test.

    * `concurrently/1` releases all funs from one barrier and returns their results.
    * `wait_lock_waiters!/1` waits until that many backends queue on any lock.
    * `hold!/1` runs `fun` in an open transaction of another process (take row locks
      there); `wait_blocked_on!/1` waits until some backend queues behind it, and
      `release!/1` commits and returns `fun`'s value.
  """

  use ExUnit.CaseTemplate, async: false

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Repo

  @timeout 5_000

  using do
    quote do
      import Ecto.Query
      import SymmetryControl.ConcurrencyCase
      import SymmetryControl.Db
      import SymmetryControl.TestEnv

      alias SymmetryControl.ExecutionWorld, as: World
      alias SymmetryControl.Fixtures
      alias SymmetryControl.Repo
    end
  end

  setup %{async: false} do
    Sandbox.mode(Repo, :auto)

    on_exit(fn ->
      SymmetryControl.Db.reset!()
      Sandbox.mode(Repo, :manual)
    end)
  end

  def concurrently(funs) do
    tasks =
      Enum.map(funs, fn fun ->
        Task.async(fn ->
          receive do
            :go -> fun.()
          end
        end)
      end)

    Enum.each(tasks, &send(&1.pid, :go))
    Task.await_many(tasks, 15_000)
  end

  def hold!(fun) do
    test = self()

    task =
      Task.async(fn ->
        {:ok, value} =
          Repo.transaction(fn ->
            value = fun.()
            send(test, {:held, self(), backend_pid()})

            receive do
              :release -> value
            end
          end)

        value
      end)

    holder = task.pid
    assert_receive {:held, ^holder, backend}, @timeout
    %{task: task, backend: backend}
  end

  def release!(%{task: task}) do
    send(task.pid, :release)
    Task.await(task, @timeout)
  end

  def backend_pid do
    %{rows: [[pid]]} = Repo.query!("SELECT pg_backend_pid()")
    pid
  end

  @doc "Polls (2 ms) until a backend is blocked by the holder, or fails after 5 s."
  def wait_blocked_on!(%{backend: backend}), do: poll_blocked(backend, System.monotonic_time(:millisecond) + @timeout)

  @doc "`wait_blocked_on!/1` sees the first waiter only; later ones queue behind that waiter."
  def wait_lock_waiters!(count, attempts \\ 2_500) do
    %{rows: [[waiting]]} =
      Repo.query!("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'")

    cond do
      waiting >= count ->
        :ok

      attempts == 0 ->
        flunk("expected #{count} lock waiters, saw #{waiting}")

      true ->
        receive do
        after
          2 -> wait_lock_waiters!(count, attempts - 1)
        end
    end
  end

  defp poll_blocked(backend, deadline) do
    %{rows: [[blocked?]]} =
      Repo.query!("SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))", [backend])

    cond do
      blocked? ->
        :ok

      System.monotonic_time(:millisecond) > deadline ->
        flunk("no backend became blocked on the held transaction")

      true ->
        receive do
        after
          2 -> poll_blocked(backend, deadline)
        end
    end
  end
end
