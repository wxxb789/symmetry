defmodule SymmetryControl.RunsConcurrencyTest do
  @moduledoc """
  Proves the terminal decision on the real PostgreSQL row lock, not a sandboxed snapshot.

  Each racing request checks out a non-transactional connection so both transactions commit
  for real and contend on `SELECT ... FOR UPDATE`.
  """

  use ExUnit.Case, async: false

  import SymmetryControl.AuthFixtures
  import Ecto.Query

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)
    :ok
  end

  test "two concurrent identical terminal submissions classify as accepted plus replay" do
    run = committed_run()
    credential = instance_credential(run)
    body = terminal_body(run, "concurrent-identical", "succeeded")

    results = concurrently(2, fn -> Runs.settle_terminal(run.run_id, "concurrent-identical", body, credential) end)

    assert results |> Enum.map(&outcome/1) |> Enum.sort() == [:accepted, :replayed]
  end

  test "two concurrent differing terminal bodies from an unsettled row classify as accepted plus conflict, never a crash" do
    run = committed_run()
    credential = instance_credential(run)
    body_a = terminal_body(run, "concurrent-conflict", "succeeded")
    body_b = terminal_body(run, "concurrent-conflict", "failed")

    results =
      concurrently_each([
        fn -> Runs.settle_terminal(run.run_id, "concurrent-conflict", body_a, credential) end,
        fn -> Runs.settle_terminal(run.run_id, "concurrent-conflict", body_b, credential) end
      ])

    assert results |> Enum.map(&outcome/1) |> Enum.sort() == [:accepted, {:error, :idempotency_conflict}]
  end

  test "Fence.authorize_owner!/2 FOR SHARE lock blocks concurrent Accounts.revoke_instance/2 in PostgreSQL" do
    run = committed_run()
    parent = self()

    # Hold FOR SHARE inside a real PG transaction via Fence.authorize_owner!, then verify
    # Accounts.revoke_instance/2 blocks until the transaction commits (proving FOR SHARE, not FOR KEY SHARE).
    holder =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Repo.transaction(fn ->
            row =
              Repo.one!(
                from(r in "runs",
                  where: r.id == type(^run.run_id, :binary_id),
                  select: %{id: r.id, instance_id: r.instance_id}
                )
              )

            row = %{id: Ecto.UUID.load!(row.id), instance_id: Ecto.UUID.load!(row.instance_id)}
            :ok = SymmetryControl.Execution.Fence.authorize_owner!(row, run.instance_credential)
            send(parent, :lock_held)

            receive do
              :release -> :ok
            after
              5_000 -> :timeout
            end
          end)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive :lock_held, 5_000

    revoker =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          res = Accounts.revoke_instance(run.instance_credential.instance_id, run.instance_credential.user_id)
          send(parent, {:revoked, res})
          res
        after
          Sandbox.checkin(Repo)
        end
      end)

    # Wait until PostgreSQL actually reports the revoker blocked on a lock (proves real PG contention,
    # not merely a slow worker spawn; FOR KEY SHARE would let revoke_instance commit without blocking).
    assert wait_for_pg_lock_wait!(run.instance_credential.instance_id),
           "expected Accounts.revoke_instance/2 to block on instances FOR SHARE in pg_stat_activity"
    refute_receive {:revoked, _}, 0
    send(holder.pid, :release)
    assert {:ok, :ok} = Task.await(holder, 5_000)
    assert :ok = Task.await(revoker, 5_000)
    assert_receive {:revoked, :ok}, 5_000
  end

  defp wait_for_pg_lock_wait!(_instance_id, attempts \\ 50)
  defp wait_for_pg_lock_wait!(_instance_id, 0), do: false

  defp wait_for_pg_lock_wait!(instance_id, attempts) do
    waiting? =
      Repo.one!(
        from(a in fragment("pg_stat_activity"),
          where: a.wait_event_type == "Lock" and ilike(a.query, "%UPDATE \"instances\"%"),
          select: count(a.pid) > 0
        )
      )

    if waiting? do
      true
    else
      Process.sleep(20)
      wait_for_pg_lock_wait!(instance_id, attempts - 1)
    end
  end

  defp committed_run do
    user = user()
    {instance, _token} = instance(user)

    Map.put(run(instance), :instance_credential, %Credential{
      kind: :instance_token,
      id: instance.id,
      instance_id: instance.id,
      user_id: user.id,
      record: instance
    })
  end

  defp instance_credential(run), do: run.instance_credential

  defp terminal_body(run, transition_id, state) do
    %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => 1,
      "claim_id" => run.claim_id,
      "transition_id" => transition_id,
      "runtime_epoch" => 0,
      "state" => state
    }
  end

  defp outcome({:ok, {outcome, _receipt}}), do: outcome
  defp outcome(other), do: other

  defp concurrently(count, fun) do
    concurrently_each(List.duplicate(fun, count))
  end

  defp concurrently_each(funs) do
    parent = self()

    tasks =
      for fun <- funs do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)
          send(parent, {:ready, self()})

          receive do
            :go -> :ok
          after
            5_000 -> :timeout
          end

          try do
            fun.()
          after
            Sandbox.checkin(Repo)
          end
        end)
      end

    for _fun <- funs, do: assert_receive({:ready, _pid}, 5_000)
    Enum.each(tasks, &send(&1.pid, :go))
    Task.await_many(tasks, 15_000)
  end
end
