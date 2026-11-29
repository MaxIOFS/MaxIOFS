import { describe, it, expect, vi } from 'vitest';
import { fireEvent, screen } from '@testing-library/react';
import { render } from '@/test/utils/test-utils';
import { ObjectFilterPanel } from '@/components/ObjectFilterPanel';

// A size typed with decimals is sent as whole bytes, the only sizes the
// search takes.
describe('ObjectFilterPanel sizes', () => {
  it('gives whole bytes for a size typed with decimals', () => {
    const onFiltersChange = vi.fn();
    render(<ObjectFilterPanel filters={{}} onFiltersChange={onFiltersChange} onClear={vi.fn()} />);

    fireEvent.change(screen.getByPlaceholderText('Min'), { target: { value: '0.3' } });
    expect(onFiltersChange).toHaveBeenLastCalledWith({ minSize: 307 });

    fireEvent.change(screen.getByPlaceholderText('Max'), { target: { value: '1.1' } });
    expect(onFiltersChange).toHaveBeenLastCalledWith({ maxSize: 1153434 });
  });

  it('shows a size in the unit chosen, and a new unit applies to the number shown', () => {
    const onFiltersChange = vi.fn();
    const { rerender } = render(<ObjectFilterPanel filters={{ minSize: 1536 }} onFiltersChange={onFiltersChange} onClear={vi.fn()} />);
    const min = screen.getByPlaceholderText('Min') as HTMLInputElement;
    expect(min.value).toBe('1.5');

    rerender(<ObjectFilterPanel filters={{ minSize: 2 * 1024 * 1024 }} onFiltersChange={onFiltersChange} onClear={vi.fn()} />);
    expect(min.value).toBe('2048');

    rerender(<ObjectFilterPanel filters={{ minSize: 5 * 1024 }} onFiltersChange={onFiltersChange} onClear={vi.fn()} />);
    expect(min.value).toBe('5');
    fireEvent.change(screen.getAllByRole('combobox')[0], { target: { value: 'MB' } });
    expect(onFiltersChange).toHaveBeenLastCalledWith({ minSize: 5 * 1024 * 1024 });
  });
});
