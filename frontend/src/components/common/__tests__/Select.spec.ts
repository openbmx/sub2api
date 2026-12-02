import { DOMWrapper, mount } from '@vue/test-utils'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'

import Select from '../Select.vue'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  }
})

const originalInnerWidth = window.innerWidth
let unmountWrapper: (() => void) | undefined

const setViewportWidth = (width: number) => {
  Object.defineProperty(window, 'innerWidth', {
    configurable: true,
    value: width,
  })
}

const mockTriggerRect = (left: number, width: number) => {
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockReturnValue({
    x: left,
    y: 20,
    top: 20,
    right: left + width,
    bottom: 60,
    left,
    width,
    height: 40,
    toJSON: () => ({}),
  })
}

const openSelect = async () => {
  const wrapper = mount(Select, {
    props: {
      modelValue: null,
      options: [
        {
          value: 'example',
          label: 'very-long-unbroken-option-value-that-must-not-overflow',
        },
      ],
    },
  })
  unmountWrapper = () => wrapper.unmount()

  await wrapper.get('button').trigger('click')
  await nextTick()

  return document.body.querySelector<HTMLElement>('.select-dropdown-portal')
}

afterEach(() => {
  unmountWrapper?.()
  unmountWrapper = undefined
  document.body.innerHTML = ''
  setViewportWidth(originalInnerWidth)
  vi.useRealTimers()
  vi.restoreAllMocks()
})

describe('Select dropdown viewport constraints', () => {
  it('preserves the existing 200px minimum width when space is available', async () => {
    setViewportWidth(1024)
    mockTriggerRect(20, 80)

    const dropdown = await openSelect()

    expect(dropdown).not.toBeNull()
    expect(dropdown?.style.left).toBe('20px')
    expect(dropdown?.style.minWidth).toBe('200px')
    expect(dropdown?.style.maxWidth).toBe('996px')
  })

  it('shrinks the minimum width to fit near the right viewport edge', async () => {
    setViewportWidth(320)
    mockTriggerRect(220, 80)

    const dropdown = await openSelect()

    expect(dropdown).not.toBeNull()
    expect(dropdown?.style.left).toBe('220px')
    expect(dropdown?.style.minWidth).toBe('92px')
    expect(dropdown?.style.maxWidth).toBe('92px')
  })

  it('clamps a trigger left of the viewport to the safe padding', async () => {
    setViewportWidth(320)
    mockTriggerRect(-20, 80)

    const dropdown = await openSelect()

    expect(dropdown).not.toBeNull()
    expect(dropdown?.style.left).toBe('8px')
    expect(dropdown?.style.minWidth).toBe('200px')
    expect(dropdown?.style.maxWidth).toBe('304px')
  })

  it('clamps an offscreen-right trigger position to the viewport boundary', async () => {
    setViewportWidth(320)
    mockTriggerRect(400, 80)

    const dropdown = await openSelect()

    expect(dropdown).not.toBeNull()
    expect(dropdown?.style.left).toBe('312px')
    expect(dropdown?.style.minWidth).toBe('0px')
    expect(dropdown?.style.maxWidth).toBe('0px')
  })
})

describe('Select remote search', () => {
  const mountRemoteSelect = (props: Record<string, unknown> = {}) => {
    const wrapper = mount(Select, {
      props: {
        modelValue: null,
        remote: true,
        options: [
          { value: 'alpha', label: 'Alpha account' },
          { value: 'beta', label: 'Beta account' },
        ],
        ...props,
      },
    })
    unmountWrapper = () => wrapper.unmount()
    return wrapper
  }

  const openDropdown = async () => {
    const dropdown = document.body.querySelector<HTMLElement>('.select-dropdown-portal')
    expect(dropdown).not.toBeNull()
    return dropdown as HTMLElement
  }

  const typeSearchQuery = async (query: string) => {
    const dropdown = await openDropdown()
    const input = dropdown.querySelector<HTMLInputElement>('.select-search-input')
    expect(input).not.toBeNull()
    input!.value = query
    input!.dispatchEvent(new Event('input'))
    await nextTick()
  }

  it('emits debounced search events and skips local filtering in remote mode', async () => {
    vi.useFakeTimers()
    const wrapper = mountRemoteSelect()
    await wrapper.get('button').trigger('click')
    await nextTick()

    await typeSearchQuery('zzz')

    // 防抖窗口内不触发。
    expect(wrapper.emitted('search')).toBeUndefined()
    await vi.advanceTimersByTimeAsync(300)

    expect(wrapper.emitted('search')).toEqual([['zzz']])
    // 远程模式不做本地过滤：无命中的 query 下选项仍完整展示（由父组件更新 options）。
    const dropdown = await openDropdown()
    const labels = [...dropdown.querySelectorAll('.select-option-label')].map((el) => el.textContent)
    expect(labels).toContain('Alpha account')
    expect(labels).toContain('Beta account')
  })

  it('does not emit search when the dropdown closes and the query resets', async () => {
    vi.useFakeTimers()
    const wrapper = mountRemoteSelect()
    await wrapper.get('button').trigger('click')
    await nextTick()

    await typeSearchQuery('hidden')

    // 关闭下拉：排队中的防抖定时器应被取消，也不应因 query 重置而尾随 emit。
    await wrapper.get('button').trigger('click')
    await nextTick()
    await vi.advanceTimersByTimeAsync(300)

    expect(wrapper.emitted('search')).toBeUndefined()
  })

  it('shows the loading text instead of empty text while loading with no options', async () => {
    const wrapper = mountRemoteSelect({ options: [], loading: true })
    await wrapper.get('button').trigger('click')
    await nextTick()

    const dropdown = await openDropdown()
    expect(dropdown.querySelector('.select-empty')?.textContent).toContain('common.loading')
  })

  it('keeps local filtering and emits nothing when remote is not set', async () => {
    vi.useFakeTimers()
    const wrapper = mount(Select, {
      props: {
        modelValue: null,
        searchable: true,
        options: [
          { value: 'alpha', label: 'Alpha account' },
          { value: 'beta', label: 'Beta account' },
        ],
      },
    })
    unmountWrapper = () => wrapper.unmount()
    await wrapper.get('button').trigger('click')
    await nextTick()

    await typeSearchQuery('alpha')
    await vi.advanceTimersByTimeAsync(300)

    expect(wrapper.emitted('search')).toBeUndefined()
    const dropdown = await openDropdown()
    const labels = [...dropdown.querySelectorAll('.select-option-label')].map((el) => el.textContent)
    expect(labels).toEqual(['Alpha account'])
  })
})

describe('Select searchable and creatable options', () => {
  const searchModels = async (
    query: string,
    props: { preferOptionFocus?: boolean; options?: { id: string; display_name: string }[] } = {},
  ) => {
    const wrapper = mount(Select, {
      props: {
        modelValue: null,
        'onUpdate:modelValue': (value) => wrapper.setProps({ modelValue: value }),
        options: [{ id: 'kimi-k3.1-pro', display_name: 'Kimi Pro' }],
        valueKey: 'id',
        labelKey: 'display_name',
        searchable: true,
        creatable: true,
        creatablePrefix: 'Use custom model',
        ...props,
      },
    })
    unmountWrapper = () => wrapper.unmount()
    await wrapper.get('button').trigger('click')

    const dropdown = new DOMWrapper(document.body).get('.select-dropdown-portal')
    const input = dropdown.get('input')
    await input.setValue(query)
    return { wrapper, input, options: dropdown.findAll('[role="option"]') }
  }

  it('finds a model by its ID while the custom option stays clickable', async () => {
    const { wrapper, options } = await searchModels('K3.1', { preferOptionFocus: true })

    expect(options.map((option) => option.text())).toEqual(['Use custom model "K3.1"', 'Kimi Pro'])
    await options[0].trigger('click')
    expect(wrapper.emitted('update:modelValue')).toEqual([['K3.1']])
  })

  it('selects the typed search term by default even if a catalog model matches', async () => {
    const { wrapper, input } = await searchModels('gpt', {
      options: [{ id: 'gpt-5.4', display_name: 'GPT 5.4' }],
    })

    await input.trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('update:modelValue')).toEqual([['gpt']])
  })

  it.each(['gpt-5.4', 'Gpt-5.4'])('prefers an exact model match for %s on Enter', async (query) => {
    const { wrapper, input } = await searchModels(query, {
      preferOptionFocus: true,
      options: [
        { id: 'gpt-5.4-mini', display_name: 'GPT 5.4 Mini' },
        { id: 'gpt-5.4', display_name: 'GPT 5.4' },
      ],
    })

    await input.trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('update:modelValue')).toEqual([['gpt-5.4']])
  })

  it.each(['gpt-5.4', 'GPT-5.4'])('prefers a matching model ID over the label %s on Enter', async (query) => {
    const { wrapper, input } = await searchModels(query, {
      preferOptionFocus: true,
      options: [
        { id: 'alias-1', display_name: query },
        { id: 'gpt-5.4', display_name: 'GPT 5.4' },
      ],
    })

    await input.trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('update:modelValue')).toEqual([['gpt-5.4']])
  })

  it('selects the matching catalog model on Enter', async () => {
    const { wrapper, input, options } = await searchModels('K3.1', { preferOptionFocus: true })

    expect(options.map((option) => option.text())).toEqual(['Use custom model "K3.1"', 'Kimi Pro'])
    await input.trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('update:modelValue')).toEqual([['kimi-k3.1-pro']])
  })

  it('selects the trimmed custom ID on Enter when no catalog model matches', async () => {
    const { wrapper, input } = await searchModels('  kimi-k9  ', { preferOptionFocus: true })

    await input.trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('update:modelValue')).toEqual([['kimi-k9']])
  })

  it('offers an unlisted model and shows its trimmed ID after selection', async () => {
    const { wrapper, options } = await searchModels('  kimi-k3  ')

    expect(options.map((option) => option.text())).toEqual(['Use custom model "kimi-k3"'])
    await options[0].trigger('click')
    expect(wrapper.emitted('update:modelValue')).toEqual([['kimi-k3']])
    expect(wrapper.get('button').text()).toBe('kimi-k3')
  })

  it('shows only the existing option when the search exactly matches its ID', async () => {
    const { options } = await searchModels('kimi-k3.1-pro')

    expect(options.map((option) => option.text())).toEqual(['Kimi Pro'])
  })
})
