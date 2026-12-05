/**
 * shadcn/ui Input — Base UI variant, vendored from the shadcn registry
 * (bases/base/ui/input.tsx) with this app's token set.
 */

import { Input as InputPrimitive } from '@base-ui/react/input'
import * as React from 'react'

import { cn } from '@/lib/utils'

function Input({ className, type, ...props }: React.ComponentProps<'input'>) {
  return <InputPrimitive type={type} data-slot="input" className={cn('cn-input', className)} {...props} />
}

export { Input }
