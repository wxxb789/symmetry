import type { Meta, StoryObj } from "storybook-solidjs-vite";
import { createFixtureSource } from "../workroom/fixture-source.ts";
import { FixtureWorkroom } from "../workroom/fixture-workroom.tsx";

const meta = {
  title: "Shell/Workroom",
  component: FixtureWorkroom,
} satisfies Meta<typeof FixtureWorkroom>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Streaming: Story = {
  args: { source: () => createFixtureSource({ cutSeq: 400, windowSize: 400, activeTurns: [{ run_id: "r", turn_id: "t" }] }) },
};

export const Settled: Story = {
  args: { source: () => createFixtureSource({ cutSeq: 60, windowSize: 60 }) },
};
