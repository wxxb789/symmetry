defmodule SymmetryControl.RunsConcurrencyTest do
  @moduledoc """
  Proves the terminal decision on the real PostgreSQL row lock, not a sandboxed snapshot.

  Each racing request checks out a non-transactional connection so both transactions commit
  for real and contend on `SELECT ... FOR UPDATE`.
  """

  use ExUnit.Case, async: false

  import SymmetryControl.AuthFixtures

  alias Ecto.Adapters.SQL.Sandbox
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
