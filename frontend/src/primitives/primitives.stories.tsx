import type { Meta, StoryObj } from "storybook-solidjs-vite";
import { PrimitivesFixture } from "./primitives-fixture.tsx";

const meta = {
  title: "Primitives/Step 1A fixture",
  component: PrimitivesFixture,
} satisfies Meta<typeof PrimitivesFixture>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Fixture: Story = {};
