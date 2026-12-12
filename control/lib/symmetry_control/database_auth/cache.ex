defmodule SymmetryControl.DatabaseAuth.Cache do
  @moduledoc false

  use GenServer

  @table :symmetry_database_auth_cache
  @table_options [:named_table, :public, :set, read_concurrency: true, write_concurrency: true]

  def start_link(_options) do
    GenServer.start_link(__MODULE__, :ok, name: __MODULE__)
  end

  @impl true
  def init(:ok) do
    ensure_table()
    {:ok, @table}
  end

  @doc false
  @spec ensure_table() :: atom()
  def ensure_table do
    case :ets.whereis(@table) do
      :undefined -> create_table()
      _reference -> @table
    end
  end

  defp create_table do
    :ets.new(@table, @table_options)
  rescue
    ArgumentError -> @table
  end
end
