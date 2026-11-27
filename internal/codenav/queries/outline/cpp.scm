(function_definition declarator: (function_declarator declarator: (identifier) @name)) @definition.function
(struct_specifier name: (type_identifier) @name body: (_)) @definition.class
(translation_unit (declaration declarator: (init_declarator declarator: (identifier) @name)) @definition.variable)
(translation_unit (declaration declarator: (identifier) @name) @definition.variable)
(translation_unit (preproc_def name: (identifier) @name) @definition.constant)
(translation_unit (preproc_function_def name: (identifier) @name) @definition.function)
(class_specifier name: (type_identifier) @name body: (_)) @definition.class
