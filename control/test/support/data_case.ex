defmodule SymmetryControl.DataCase do
  @moduledoc false

  defmacro __using__(opts) do
    quote do
      use ExUnit.Case, unquote(opts)

      import Ecto.Query

      alias Ecto.Adapters.SQL.Sandbox
      alias SymmetryControl.Repo

      setup do
        pid = Sandbox.start_owner!(Repo, shared: false)
        on_exit(fn -> Sandbox.stop_owner(pid) end)
        :ok
      end
    end
  end
end
