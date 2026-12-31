defmodule SymmetryControl.TestEnv do
  @moduledoc "Process-global overrides. Application env and telemetry need `async: false`, except `capture_queries/1`."

  @doc "Sets `:symmetry_control` application env for this test and restores it afterwards."
  def put_env(key, value) do
    previous = Application.fetch_env(:symmetry_control, key)
    Application.put_env(:symmetry_control, key, value)

    ExUnit.Callbacks.on_exit(fn ->
      case previous do
        {:ok, old} -> Application.put_env(:symmetry_control, key, old)
        :error -> Application.delete_env(:symmetry_control, key)
      end
    end)
  end

  @doc "Runs `fun`, returning `{result, sql_statements}` for queries issued by this process."
  def capture_queries(fun) do
    ref = make_ref()

    :telemetry.attach(
      ref,
      [:symmetry_control, :repo, :query],
      &__MODULE__.handle_query/4,
      {self(), ref}
    )

    try do
      result = fun.()
      {result, drain(ref, [])}
    after
      :telemetry.detach(ref)
    end
  end

  @doc false
  def handle_query(_event, _measurements, %{query: query}, {owner, ref}) do
    if self() == owner, do: send(owner, {ref, query})
  end

  defp drain(ref, acc) do
    receive do
      {^ref, query} -> drain(ref, [query | acc])
    after
      0 -> Enum.reverse(acc)
    end
  end
end
