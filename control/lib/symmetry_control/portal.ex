defmodule SymmetryControl.Portal do
  @moduledoc """
  Team-scoped read projections and lightweight portal mutations backing the
  Solid 2.0 web portal (Inbox, Board, Workroom overview, Archive/Memory, Fleet).
  """

  alias SymmetryControl.Portal.Archive, as: PortalArchive
  alias SymmetryControl.Portal.Fleet, as: PortalFleet
  alias SymmetryControl.Portal.Workspace, as: PortalWorkspace

  defdelegate list_inbox(credential), to: PortalWorkspace
  defdelegate list_board(credential, params \\ %{}), to: PortalWorkspace
  defdelegate create_task(credential, attrs), to: PortalWorkspace
  defdelegate update_task_state(credential, task_id, next_state), to: PortalWorkspace
  defdelegate workroom_overview(credential, workroom_id), to: PortalWorkspace

  defdelegate list_sessions(credential, params \\ %{}), to: PortalArchive
  defdelegate session_turns(credential, session_id, params \\ %{}), to: PortalArchive
  defdelegate list_memory_notes(credential), to: PortalArchive
  defdelegate toggle_memory_pin(credential, note_id, pinned), to: PortalArchive

  defdelegate fleet_overview(credential), to: PortalFleet

  @doc false
  def uuid_str(nil), do: nil
  def uuid_str(<<_::128>> = bin), do: Ecto.UUID.load!(bin)
  def uuid_str(str) when is_binary(str), do: str

  @doc false
  def iso(nil), do: nil
  def iso(%DateTime{} = dt), do: DateTime.to_iso8601(dt)
  def iso(other), do: to_string(other)
end
