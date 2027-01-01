defmodule SymmetryControl.Db do
  @moduledoc """
  Schema-agnostic row access for assertions and hand-shaped state.

      row!("runs", id: run_id).state
      rows("run_stops", run_id: run_id)
      update!("leases", [run_id: run_id], expires_at: past)

  UUID columns are accepted and returned as strings; keys are atoms.
  """

  import Ecto.Query

  alias SymmetryControl.Repo

  def rows(table, filters \\ []) do
    types = columns(table)

    from(t in table, select: map(t, ^Map.keys(types)))
    |> filtered(filters, types)
    |> Repo.all()
    |> Enum.map(fn row -> Map.new(row, fn {key, value} -> {key, load(value, types[key])} end) end)
  end

  @doc "The single matching row, or nil."
  def row(table, filters) do
    case rows(table, filters) do
      [] -> nil
      [row] -> row
    end
  end

  def row!(table, filters), do: row(table, filters) || raise("no row in #{table} for #{inspect(filters)}")

  def count(table, filters \\ []), do: length(rows(table, filters))

  def update!(table, filters, changes) do
    types = columns(table)
    set = Enum.map(changes, fn {key, value} -> {key, dump(value, types[key])} end)
    {count, _} = from(t in table) |> filtered(filters, types) |> Repo.update_all(set: set)
    count > 0 || raise("no row in #{table} for #{inspect(filters)}")
    count
  end

  @doc "Inserts one row and returns its `id`."
  def insert!(table, attrs) do
    types = columns(table)
    row = Map.new(attrs, fn {key, value} -> {key, dump(value, types[key])} end)
    row = if types[:id] == "uuid", do: Map.put_new(row, :id, Ecto.UUID.bingenerate()), else: row
    {1, _} = Repo.insert_all(table, [row])
    load(row[:id], types[:id])
  end

  @doc """
  Deletes every committed row except the schema version, its identity and the seeded team.

  Refuses a database whose name does not end in `_test` (plus an optional
  `MIX_TEST_PARTITION` number). The role must be a superuser.
  """
  def reset! do
    database = Repo.config()[:database]

    if !(database =~ ~r/_test\d*\z/) do
      raise "refusing to wipe #{inspect(database)}: the test database name must end in _test"
    end

    %{rows: tables} =
      Repo.query!(
        "SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename NOT IN ('schema_migrations', 'schema_identity', 'teams')"
      )

    {:ok, _} =
      Repo.transaction(fn ->
        # Replica role skips FK triggers, so no delete order has to be maintained.
        Repo.query!("SET LOCAL session_replication_role = replica")
        Enum.each(tables, fn [table] -> Repo.query!(~s(DELETE FROM "#{table}")) end)
        Repo.query!("DELETE FROM teams WHERE slug <> 'default'")
      end)

    :ok
  end

  defp filtered(query, filters, types) do
    Enum.reduce(filters, query, fn
      {key, nil}, query -> where(query, [t], is_nil(field(t, ^key)))
      {key, value}, query -> where(query, [t], field(t, ^key) == ^dump(value, types[key]))
    end)
  end

  defp columns(table) do
    case :persistent_term.get({__MODULE__, table}, nil) do
      nil ->
        %{rows: rows} =
          Repo.query!(
            "SELECT column_name, udt_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1",
            [table]
          )

        rows != [] || raise ArgumentError, "unknown table #{table}"
        types = Map.new(rows, fn [name, type] -> {String.to_atom(name), type} end)
        :persistent_term.put({__MODULE__, table}, types)
        types

      types ->
        types
    end
  end

  defp dump(value, "uuid") when is_binary(value) and byte_size(value) == 36, do: Ecto.UUID.dump!(value)
  defp dump(value, _type), do: value

  defp load(<<_::128>> = value, "uuid"), do: Ecto.UUID.load!(value)
  defp load(value, _type), do: value
end
