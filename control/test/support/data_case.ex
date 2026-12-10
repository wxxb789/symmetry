defmodule SymmetryControl.DataCase do
  @moduledoc false

  defmacro __using__(opts) do
    {ownership_timeout, case_opts} = Keyword.pop(opts, :ownership_timeout, 120_000)

    quote do
      use ExUnit.Case, unquote(case_opts)

      import Ecto.Query

      alias Ecto.Adapters.SQL.Sandbox
      alias SymmetryControl.Repo

      setup do
        pid = Sandbox.start_owner!(Repo, shared: false, ownership_timeout: unquote(ownership_timeout))
        on_exit(fn -> Sandbox.stop_owner(pid) end)
        :ok
      end
    end
  end
end
