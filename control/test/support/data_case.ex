defmodule SymmetryControl.DataCase do
  @moduledoc """
  Base case for every test that touches PostgreSQL. `async: true` unless told otherwise.

      use SymmetryControl.DataCase                 # sandboxed, async
      use SymmetryControl.DataCase, async: false   # shared sandbox; write down why

  Each test owns one sandbox transaction. Processes started by the test (Tasks,
  channels) reach it through `$callers`; `async: false` shares it with everyone.
  Imports `Ecto.Query`, `SymmetryControl.Db` and `SymmetryControl.TestEnv`.
  Tests needing real concurrent connections use `SymmetryControl.ConcurrencyCase`.
  """

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Repo

  defmacro __using__(opts) do
    quote do
      use ExUnit.Case, unquote(Keyword.put_new(opts, :async, true))

      import Ecto.Query
      import SymmetryControl.Db
      import SymmetryControl.TestEnv

      alias SymmetryControl.ExecutionWorld, as: World
      alias SymmetryControl.Fixtures
      alias SymmetryControl.Repo

      setup tags, do: SymmetryControl.DataCase.checkout(tags)
    end
  end

  @doc false
  def checkout(tags) do
    owner = Sandbox.start_owner!(Repo, shared: not tags.async)
    ExUnit.Callbacks.on_exit(fn -> Sandbox.stop_owner(owner) end)
    :ok
  end
end
