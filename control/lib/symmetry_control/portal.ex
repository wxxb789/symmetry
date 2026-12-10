defmodule SymmetryControl.Portal do
  @moduledoc """
  Team-scoped read projections and lightweight portal mutations backing the
  Solid 2.0 web portal (Inbox, Board, Workroom overview, Archive/Memory, Fleet).
  """

  alias SymmetryControl.Portal.Archive, as: PortalArchive
  alias SymmetryControl.Portal.Fleet, as: PortalFleet
  alias SymmetryControl.Portal.Inbox, as: PortalInbox
  alias SymmetryControl.Portal.Workspace, as: PortalWorkspace

  @canonical_uuid_re ~r/^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/
  @max_pg_int 2_147_483_647

  defdelegate list_inbox(credential), to: PortalInbox
  defdelegate list_board(credential, params \\ %{}), to: PortalWorkspace
  defdelegate create_task(credential, attrs), to: PortalWorkspace
  defdelegate update_task_state(credential, task_id, attrs), to: PortalWorkspace
  defdelegate workroom_overview(credential, workroom_id), to: PortalWorkspace
  defdelegate relay_invite(credential, workroom_id, attrs), to: PortalWorkspace

  defdelegate list_sessions(credential, params \\ %{}), to: PortalArchive
  defdelegate session_turns(credential, session_id, params \\ %{}), to: PortalArchive
  defdelegate list_memory_notes(credential, params \\ %{}), to: PortalArchive
  defdelegate list_memory_note_revisions(credential, note_id, params \\ %{}), to: PortalArchive
  defdelegate toggle_memory_pin(credential, note_id, attrs), to: PortalArchive

  defdelegate fleet_overview(credential), to: PortalFleet

  @doc false
  def canonical_uuid(value) when is_binary(value) do
    if Regex.match?(@canonical_uuid_re, value), do: Ecto.UUID.cast(value), else: :error
  end

  def canonical_uuid(_), do: :error

  @doc false
  def dump_canonical_uuid(value) do
    with {:ok, uuid} <- canonical_uuid(value) do
      Ecto.UUID.dump(uuid)
    end
  end

  @doc false
  def parse_pg_pos_int(nil, default), do: {:ok, default}
  def parse_pg_pos_int("", default), do: {:ok, default}

  def parse_pg_pos_int(value, _default) when is_integer(value) do
    if value >= 1 and value <= @max_pg_int, do: {:ok, value}, else: {:error, :invalid_param}
  end

  def parse_pg_pos_int(value, _default) when is_binary(value) do
    case Integer.parse(String.trim(value)) do
      {n, ""} when n >= 1 and n <= @max_pg_int -> {:ok, n}
      _ -> {:error, :invalid_param}
    end
  end

  def parse_pg_pos_int(_, _default), do: {:error, :invalid_param}

  @doc false
  def parse_non_neg_int(nil, default), do: {:ok, default}
  def parse_non_neg_int("", default), do: {:ok, default}

  def parse_non_neg_int(value, _default) when is_integer(value) do
    if value >= 0 and value <= @max_pg_int, do: {:ok, value}, else: {:error, :invalid_param}
  end

  def parse_non_neg_int(value, _default) when is_binary(value) do
    case Integer.parse(String.trim(value)) do
      {n, ""} when n >= 0 and n <= @max_pg_int -> {:ok, n}
      _ -> {:error, :invalid_param}
    end
  end

  def parse_non_neg_int(_, _default), do: {:error, :invalid_param}

  @doc false
  def uuid_str(nil), do: nil
  def uuid_str(<<_::128>> = bin), do: Ecto.UUID.load!(bin)
  def uuid_str(str) when is_binary(str), do: str

  @doc false
  def iso(nil), do: nil
  def iso(%DateTime{} = dt), do: DateTime.to_iso8601(dt)
  def iso(other), do: to_string(other)
end
